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
	"net/url"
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
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/logging"
)

func main() {
	if err := run(); err != nil {
		slog.Error("app stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	logging.Setup()
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// gRPC サーバー。PEP は interceptor としてハンドラの前に入る
	p := pep.New(cfg, pep.NewClient(cfg.PDPURL))
	// ログを先に入れて、PEP に拒否された呼び出しも記録する
	grpcServer := grpc.NewServer(grpc.ChainUnaryInterceptor(
		logging.UnaryServerInterceptor("x-user-id", "x-justification"),
		p.UnaryServerInterceptor(),
	))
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
	handler := logging.HTTPMiddleware(encodeJustification(mux), "X-User-Id", "X-Justification")
	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}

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

// encodeJustification は X-Justification を URL エンコードしてから gateway に渡す。
// gRPC の metadata には ASCII の文字しか入れられず、grpc-gateway は日本語などを含む
// ヘッダーを黙って捨てるため。PEP 側でデコードする。
func encodeJustification(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Justification"); v != "" {
			r.Header.Set("X-Justification", url.QueryEscape(v))
		}
		next.ServeHTTP(w, r)
	})
}

// dialTarget は ":50051" のような待ち受けアドレスを接続先に変える。
func dialTarget(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "localhost" + addr
	}
	return addr
}
