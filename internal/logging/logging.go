// Package logging は app と PDP で共通の構造化ログ（log/slog）を提供する。
//
//   - gRPC の unary interceptor: メソッド、metadata、リクエスト・レスポンスのメッセージ、結果を記録する
//   - HTTP のミドルウェア: メソッド、パス、主要なヘッダー、リクエスト・レスポンスの JSON 本文を記録する
//
// PDP の HTTP は in-process 型の grpc-gateway で、gRPC の interceptor を通らない。
// そのため HTTP 側はミドルウェアで、実際に送受信した JSON を記録する。
//
// 出力形式は環境変数 LOG_FORMAT で選ぶ。
//
//	LOG_FORMAT=text（既定）  req.subject.id=alice のように、入れ子をドットでつないだキーで出す
//	LOG_FORMAT=json          1 行 1 JSON。リクエスト・レスポンスは入れ子のオブジェクトのまま出す
package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Setup は LOG_FORMAT に従って slog の既定のロガーを設定する。
func Setup() {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	var h slog.Handler
	switch strings.ToLower(os.Getenv("LOG_FORMAT")) {
	case "json":
		h = slog.NewJSONHandler(os.Stderr, opts)
	default:
		h = slog.NewTextHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(h))
}

// UnaryServerInterceptor は gRPC の呼び出しを 1 行のログに記録する。
// mdKeys は記録する metadata のキー（例: "x-user-id"）。
func UnaryServerInterceptor(mdKeys ...string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)

		attrs := []any{
			slog.String("method", info.FullMethod),
			slog.Duration("elapsed", time.Since(start)),
		}
		if md := pickMetadata(ctx, mdKeys); md.Kind() == slog.KindGroup {
			attrs = append(attrs, slog.Attr{Key: "metadata", Value: md})
		}
		if m, ok := req.(proto.Message); ok {
			attrs = append(attrs, slog.Attr{Key: "req", Value: ProtoValue(m)})
		}
		level := slog.LevelInfo
		if err != nil {
			level = slog.LevelWarn
			st := status.Convert(err)
			attrs = append(attrs, slog.String("code", st.Code().String()), slog.String("error", st.Message()))
		} else {
			attrs = append(attrs, slog.String("code", "OK"))
			if m, ok := resp.(proto.Message); ok {
				attrs = append(attrs, slog.Attr{Key: "resp", Value: ProtoValue(m)})
			}
		}
		slog.Log(ctx, level, "grpc", attrs...)
		return resp, err
	}
}

// HTTPMiddleware は HTTP のリクエストとレスポンスを 1 行のログに記録する。
// headerKeys は記録するヘッダー（リクエスト・レスポンスの両方から探す）。
func HTTPMiddleware(next http.Handler, headerKeys ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		var reqBody []byte
		if r.Body != nil {
			reqBody, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
			_ = r.Body.Close()
			r.Body = io.NopCloser(bytes.NewReader(reqBody))
		}
		// 後ろのハンドラがヘッダーを書き換えることがあるので、先に読んでおく
		reqHeader := pickHeaders(r.Header, headerKeys)
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		attrs := []any{
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("elapsed", time.Since(start)),
		}
		if reqHeader.Kind() == slog.KindGroup {
			attrs = append(attrs, slog.Attr{Key: "req_header", Value: reqHeader})
		}
		if len(reqBody) > 0 {
			attrs = append(attrs, slog.Attr{Key: "req", Value: JSONValue(reqBody)})
		}
		if h := pickHeaders(rec.Header(), headerKeys); h.Kind() == slog.KindGroup {
			attrs = append(attrs, slog.Attr{Key: "resp_header", Value: h})
		}
		if rec.body.Len() > 0 {
			attrs = append(attrs, slog.Attr{Key: "resp", Value: JSONValue(rec.body.Bytes())})
		}
		level := slog.LevelInfo
		if rec.status >= 400 {
			level = slog.LevelWarn
		}
		slog.Log(r.Context(), level, "http", attrs...)
	})
}

// ProtoValue は proto のメッセージを、ログ用の値（入れ子のグループ）に変える。
func ProtoValue(m proto.Message) slog.Value {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return slog.StringValue(err.Error())
	}
	return JSONValue(b)
}

// JSONValue は JSON を、ログ用の値（入れ子のグループ）に変える。JSON でなければ文字列のまま。
func JSONValue(b []byte) slog.Value {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return slog.StringValue(strings.TrimSpace(string(b)))
	}
	return toValue(v)
}

// toValue はオブジェクトを slog のグループにする。
// text 形式では req.subject.id=alice のようなキーになり、json 形式では入れ子のオブジェクトになる。
func toValue(v any) slog.Value {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		attrs := make([]slog.Attr, 0, len(keys))
		for _, k := range keys {
			attrs = append(attrs, slog.Attr{Key: k, Value: toValue(x[k])})
		}
		if len(attrs) == 0 {
			return slog.StringValue("{}")
		}
		return slog.GroupValue(attrs...)
	case []any:
		b, _ := json.Marshal(x)
		return slog.StringValue(string(b))
	case string:
		return slog.StringValue(x)
	case bool:
		return slog.BoolValue(x)
	case float64:
		return slog.Float64Value(x)
	case nil:
		return slog.StringValue("null")
	default:
		return slog.AnyValue(x)
	}
}

// pickMetadata は指定したキーの metadata をグループにする。1 つも無ければグループ以外を返す。
func pickMetadata(ctx context.Context, keys []string) slog.Value {
	md, _ := metadata.FromIncomingContext(ctx)
	out := map[string]any{}
	for _, k := range keys {
		if v := md.Get(k); len(v) > 0 {
			out[k] = strings.Join(v, ",")
		}
	}
	return toValue(out)
}

// pickHeaders は指定したヘッダーをグループにする。1 つも無ければグループ以外を返す。
func pickHeaders(h http.Header, keys []string) slog.Value {
	out := map[string]any{}
	for _, k := range keys {
		if v := h.Get(k); v != "" {
			out[k] = v
		}
	}
	return toValue(out)
}

type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
