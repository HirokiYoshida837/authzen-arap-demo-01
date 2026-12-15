// Package httpx は PDP の grpc-gateway（in-process 型）の設定をまとめる。
//
//   - JSON のフィールド名を snake_case のままにする、知らないメンバーは無視する
//   - ハンドラが grpc.SetHeader で指定した HTTP ステータスと Location / Retry-After を HTTP に移す
//   - エラーを application/problem+json（RFC 9457）にする
package httpx

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/problem"
)

// ハンドラから HTTP のレスポンスを指定するための gRPC metadata のキー
const (
	mdHTTPCode   = "x-http-code"
	mdLocation   = "location"
	mdRetryAfter = "retry-after"
)

// SetStatusCode は HTTP のステータスコードを指定する（例: 202 Accepted）。
func SetStatusCode(ctx context.Context, code int) {
	_ = grpc.SetHeader(ctx, metadata.Pairs(mdHTTPCode, strconv.Itoa(code)))
}

// SetLocation は Location ヘッダーを指定する。
func SetLocation(ctx context.Context, url string) {
	_ = grpc.SetHeader(ctx, metadata.Pairs(mdLocation, url))
}

// SetRetryAfter は Retry-After ヘッダー（秒）を指定する。
func SetRetryAfter(ctx context.Context, seconds int) {
	_ = grpc.SetHeader(ctx, metadata.Pairs(mdRetryAfter, strconv.Itoa(seconds)))
}

// ServeMuxOptions は PDP の gateway 用のオプションを返す。
func ServeMuxOptions() []runtime.ServeMuxOption {
	return []runtime.ServeMuxOption{
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			MarshalOptions:   protojson.MarshalOptions{UseProtoNames: true},
			UnmarshalOptions: protojson.UnmarshalOptions{DiscardUnknown: true},
		}),
		runtime.WithIncomingHeaderMatcher(incomingHeaderMatcher),
		runtime.WithOutgoingHeaderMatcher(outgoingHeaderMatcher),
		runtime.WithForwardResponseOption(forwardStatusCode),
		runtime.WithErrorHandler(problemErrorHandler),
	}
}

// incomingHeaderMatcher は HTTP ヘッダーのうち gRPC metadata に渡すものを決める。
func incomingHeaderMatcher(key string) (string, bool) {
	switch strings.ToLower(key) {
	case "idempotency-key":
		return "idempotency-key", true
	}
	return runtime.DefaultHeaderMatcher(key)
}

// outgoingHeaderMatcher は gRPC metadata のうち HTTP ヘッダーに出すものを決める。
func outgoingHeaderMatcher(key string) (string, bool) {
	switch key {
	case mdLocation:
		return "Location", true
	case mdRetryAfter:
		return "Retry-After", true
	}
	return "", false
}

func forwardStatusCode(ctx context.Context, w http.ResponseWriter, _ proto.Message) error {
	md, ok := runtime.ServerMetadataFromContext(ctx)
	if !ok {
		return nil
	}
	if v := md.HeaderMD.Get(mdHTTPCode); len(v) > 0 {
		code, err := strconv.Atoi(v[0])
		if err == nil {
			w.WriteHeader(code)
		}
	}
	return nil
}

// Problem は application/problem+json の本文（RFC 9457）。
type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
}

func problemErrorHandler(_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, _ *http.Request, err error) {
	st := status.Convert(err)
	p := Problem{Type: "about:blank", Detail: st.Message()}
	if code, httpStatus, ok := problem.From(st); ok {
		p.Type = problem.TypePrefix + code
		p.Status = httpStatus
		p.Title = strings.ReplaceAll(code, "_", " ")
	} else {
		p.Status = runtime.HTTPStatusFromCode(st.Code())
		p.Title = http.StatusText(p.Status)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}
