package pep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
)

// Client は PDP（AuthZEN / ARAP）の HTTP クライアント。
// メッセージの型は PDP と同じ生成コードを使い、JSON は protojson で読み書きする。
type Client struct {
	baseURL string
	http    *http.Client

	mu       sync.Mutex
	metadata *authzenv1.GetConfigurationResponse
}

func NewClient(baseURL string) *Client {
	return &Client{baseURL: baseURL, http: &http.Client{Timeout: 10 * time.Second}}
}

// ProblemError は PDP が返した application/problem+json のエラー（ARAP §9）。
type ProblemError struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

func (e *ProblemError) Error() string {
	return fmt.Sprintf("%d %s: %s", e.Status, e.Type, e.Detail)
}

// Code は ARAP のエラーコード（type の末尾）を返す。
func (e *ProblemError) Code() string {
	return strings.TrimPrefix(e.Type, "urn:openid:authzen:access-request:error:")
}

var (
	marshal   = protojson.MarshalOptions{UseProtoNames: true}
	unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
)

// Metadata は PDP のメタデータを返す。取れたら以降はキャッシュを使う。
func (c *Client) Metadata(ctx context.Context) (*authzenv1.GetConfigurationResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.metadata != nil {
		return c.metadata, nil
	}
	out := &authzenv1.GetConfigurationResponse{}
	if _, err := c.do(ctx, http.MethodGet, c.baseURL+"/.well-known/authzen-configuration", nil, nil, out); err != nil {
		return nil, err
	}
	if out.GetAccessRequestEndpoint() == "" {
		return nil, errors.New("PDP metadata has no access_request_endpoint")
	}
	c.metadata = out
	return out, nil
}

// Evaluate は Access Evaluation API を呼ぶ。
func (c *Client) Evaluate(ctx context.Context, req *authzenv1.EvaluationRequest) (*authzenv1.EvaluationResponse, error) {
	md, err := c.Metadata(ctx)
	if err != nil {
		return nil, err
	}
	out := &authzenv1.EvaluationResponse{}
	if _, err := c.do(ctx, http.MethodPost, md.GetAccessEvaluationEndpoint(), req, nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateAccessRequest は申請を出す。
func (c *Client) CreateAccessRequest(ctx context.Context, endpoint string, req *authzenv1.CreateAccessRequestRequest, idempotencyKey string) (*authzenv1.CreateAccessRequestResponse, error) {
	out := &authzenv1.CreateAccessRequestResponse{}
	h := http.Header{}
	h.Set("Idempotency-Key", idempotencyKey)
	if _, err := c.do(ctx, http.MethodPost, endpoint, req, h, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTask はタスクの状態を取る。Retry-After があれば一緒に返す。
func (c *Client) GetTask(ctx context.Context, statusEndpoint string) (*authzenv1.GetTaskResponse, time.Duration, error) {
	out := &authzenv1.GetTaskResponse{}
	res, err := c.do(ctx, http.MethodGet, statusEndpoint, nil, nil, out)
	if err != nil {
		return nil, 0, err
	}
	return out, parseRetryAfter(res.Header.Get("Retry-After")), nil
}

// CheckOrigin は URL が PDP のメタデータと同じ origin かを確かめる（ARAP §11.2）。
// 拒否やタスクで渡された URL に、知らないホストへリクエストを送らないため。
func (c *Client) CheckOrigin(ctx context.Context, raw string) error {
	md, err := c.Metadata(ctx)
	if err != nil {
		return err
	}
	want, err := url.Parse(md.GetAccessRequestEndpoint())
	if err != nil {
		return err
	}
	got, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if got.Scheme != want.Scheme || got.Host != want.Host {
		return fmt.Errorf("untrusted origin: %s://%s", got.Scheme, got.Host)
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, u string, in proto.Message, h http.Header, out proto.Message) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := marshal.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range h {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		p := &ProblemError{Status: res.StatusCode}
		if err := json.Unmarshal(raw, p); err != nil || p.Type == "" {
			p.Type = "about:blank"
			p.Detail = string(raw)
		}
		return res, p
	}
	if err := unmarshal.Unmarshal(raw, out); err != nil {
		return res, fmt.Errorf("decode %s %s: %w", method, u, err)
	}
	return res, nil
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}
