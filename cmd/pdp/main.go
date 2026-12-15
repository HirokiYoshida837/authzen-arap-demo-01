// pdp は AuthZEN Authorization API と ARAP を実装した PDP を起動する。
//
//	go run ./cmd/pdp
//
// 設定は環境変数で変えられる（internal/pdp/config）。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/logging"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("pdp stopped", "err", err)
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

	// 記事に貼る JSON を読みやすくするため、時刻は秒単位に丸める
	srv := server.New(cfg, func() time.Time { return time.Now().UTC().Truncate(time.Second) })

	grpcServer := srv.GRPCServer()
	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return err
	}

	handler, err := srv.HTTPHandler(ctx)
	if err != nil {
		return err
	}
	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	slog.Info("pdp started", "grpc", cfg.GRPCAddr, "http", cfg.HTTPAddr, "public_url", cfg.PublicURL,
		"approval_ttl", cfg.ApprovalTTL, "denial_ttl", cfg.DenialTTL, "task_ttl", cfg.TaskTTL)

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
		grpcServer.GracefulStop()
		return nil
	})
	return g.Wait()
}
