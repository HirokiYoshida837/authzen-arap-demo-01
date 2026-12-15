// Package echo はデモ用アプリの本体。呼び出し元とメソッド名を返すだけ。
package echo

import (
	"context"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	echov1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/demo/echo/v1"
)

type Server struct {
	echov1.UnimplementedEchoServiceServer
}

func (Server) EchoAlwaysAllow(ctx context.Context, _ *echov1.EchoAlwaysAllowRequest) (*echov1.EchoAlwaysAllowResponse, error) {
	return &echov1.EchoAlwaysAllowResponse{Message: hello(ctx)}, nil
}

func (Server) EchoAllowWhenApproved(ctx context.Context, _ *echov1.EchoAllowWhenApprovedRequest) (*echov1.EchoAllowWhenApprovedResponse, error) {
	return &echov1.EchoAllowWhenApprovedResponse{Message: hello(ctx)}, nil
}

func hello(ctx context.Context) string {
	user := "anonymous"
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if v := md.Get("x-user-id"); len(v) > 0 {
			user = v[0]
		}
	}
	method, _ := grpc.Method(ctx)
	return fmt.Sprintf("hello %s from %s", user, method)
}
