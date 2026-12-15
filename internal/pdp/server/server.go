// Package server は PDP の gRPC サーバーと HTTP（in-process 型 grpc-gateway）を組み立てる。
package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/approver"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/ars"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/httpx"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/policy"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/store"
)

// CapabilityAccessRequest は ARAP に対応していることを示す capability（ARAP §12.1）。
const CapabilityAccessRequest = "urn:openid:authzen:capability:access-request"

type Servers struct {
	Evaluation *policy.Server
	ARS        *ars.Server
	Approver   *approver.Server
	Metadata   *MetadataServer
}

func New(cfg config.Config, now func() time.Time) *Servers {
	s := store.New()
	return &Servers{
		Evaluation: policy.New(cfg, s, now),
		ARS:        ars.New(cfg, s, now),
		Approver:   approver.New(cfg, s, now),
		Metadata:   &MetadataServer{cfg: cfg},
	}
}

// GRPCServer は全サービス（承認者 API を含む）を載せた gRPC サーバーを返す。
func (s *Servers) GRPCServer() *grpc.Server {
	g := grpc.NewServer(grpc.UnaryInterceptor(logUnary))
	authzenv1.RegisterMetadataServiceServer(g, s.Metadata)
	authzenv1.RegisterAccessEvaluationServiceServer(g, s.Evaluation)
	authzenv1.RegisterAccessRequestServiceServer(g, s.ARS)
	authzenv1.RegisterApproverServiceServer(g, s.Approver)
	reflection.Register(g)
	return g
}

// HTTPHandler は in-process 型 grpc-gateway の HTTP ハンドラを返す。
// 承認者 API は載せない。
func (s *Servers) HTTPHandler(ctx context.Context) (http.Handler, error) {
	mux := runtime.NewServeMux(httpx.ServeMuxOptions()...)
	if err := authzenv1.RegisterMetadataServiceHandlerServer(ctx, mux, s.Metadata); err != nil {
		return nil, err
	}
	if err := authzenv1.RegisterAccessEvaluationServiceHandlerServer(ctx, mux, s.Evaluation); err != nil {
		return nil, err
	}
	if err := authzenv1.RegisterAccessRequestServiceHandlerServer(ctx, mux, s.ARS); err != nil {
		return nil, err
	}
	return logHTTP(mux), nil
}

// MetadataServer は /.well-known/authzen-configuration を返す。
type MetadataServer struct {
	authzenv1.UnimplementedMetadataServiceServer
	cfg config.Config
}

func (m *MetadataServer) GetConfiguration(context.Context, *authzenv1.GetConfigurationRequest) (*authzenv1.GetConfigurationResponse, error) {
	return &authzenv1.GetConfigurationResponse{
		PolicyDecisionPoint:      m.cfg.PublicURL,
		AccessEvaluationEndpoint: m.cfg.AccessEvaluationEndpoint(),
		AccessRequestEndpoint:    m.cfg.AccessRequestEndpoint(),
		Capabilities:             []string{CapabilityAccessRequest},
	}, nil
}

func logUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	slog.Info("grpc", "method", info.FullMethod, "err", err, "elapsed", time.Since(start))
	return resp, err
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
		slog.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "elapsed", time.Since(start))
	})
}
