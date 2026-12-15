// app はデモ用アプリ（gRPC サーバー + PEP interceptor）と、
// それを HTTP として公開する grpc-gateway（proxy 型）を起動する。
//
//	go run ./cmd/app
//
// 設定は環境変数で変えられる（internal/app/config）。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"

	echov1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/demo/echo/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/echo"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/pep"
)

func main() {
	if err := run(); err != nil {
		slog.Error("app stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// gRPC サーバー。PEP は interceptor としてハンドラの前に入る
	p := pep.New(cfg, pep.NewClient(cfg.PDPURL))
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(p.UnaryServerInterceptor()))
	echov1.RegisterEchoServiceServer(grpcServer, echo.Server{})
	reflection.Register(grpcServer)
	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return err
	}

	// grpc-gateway（proxy 型）。HTTP を受けて、gRPC サーバーに転送する
	mux := runtime.NewServeMux(runtime.WithIncomingHeaderMatcher(headerMatcher))
	if err := echov1.RegisterEchoServiceHandlerFromEndpoint(ctx, mux, dialTarget(cfg.GRPCAddr),
		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}); err != nil {
		return err
	}
	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: logHTTP(mux), ReadHeaderTimeout: 10 * time.Second}

	slog.Info("app started", "grpc", cfg.GRPCAddr, "http", cfg.HTTPAddr, "pdp", cfg.PDPURL,
		"wait_timeout", cfg.WaitTimeout, "poll_initial", cfg.PollInitialInterval,
		"poll_multiplier", cfg.PollMultiplier, "poll_max", cfg.PollMaxInterval)

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return grpcServer.Serve(lis) })
	g.Go(func() error {
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		grpcServer.Stop()
		return nil
	})
	return g.Wait()
}

// headerMatcher は X-User-Id / X-Justification を gRPC metadata に渡す。
func headerMatcher(key string) (string, bool) {
	switch strings.ToLower(key) {
	case "x-user-id", "x-justification":
		return strings.ToLower(key), true
	}
	return runtime.DefaultHeaderMatcher(key)
}

// dialTarget は ":50051" のような待ち受けアドレスを接続先に変える。
func dialTarget(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "localhost" + addr
	}
	return addr
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func logHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "user", r.Header.Get("X-User-Id"),
			"status", rec.status, "elapsed", time.Since(start))
	})
}
