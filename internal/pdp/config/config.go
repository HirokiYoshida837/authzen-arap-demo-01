// Package config は PDP の設定を環境変数から読む。
package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

type Config struct {
	// gRPC の待ち受けアドレス（承認者 API もここ）
	GRPCAddr string
	// HTTP（grpc-gateway）の待ち受けアドレス
	HTTPAddr string
	// レスポンスに入れる URL の基点。例: http://localhost:8081
	PublicURL string
	// 承認の有効期間
	ApprovalTTL time.Duration
	// 拒否から申請できる期限（access_request.expires_at）
	DenialTTL time.Duration
	// タスクの保持期限（task.expires_at）
	TaskTTL time.Duration
	// pending のタスクに付ける Retry-After
	RetryAfter time.Duration
}

func Default() Config {
	return Config{
		GRPCAddr:    ":50061",
		HTTPAddr:    ":8081",
		PublicURL:   "http://localhost:8081",
		ApprovalTTL: 5 * time.Minute,
		DenialTTL:   15 * time.Minute,
		TaskTTL:     24 * time.Hour,
		RetryAfter:  2 * time.Second,
	}
}

// FromEnv は既定値を環境変数で上書きした設定を返す。
func FromEnv() (Config, error) {
	c := Default()
	str := map[string]*string{
		"PDP_GRPC_ADDR":  &c.GRPCAddr,
		"PDP_HTTP_ADDR":  &c.HTTPAddr,
		"PDP_PUBLIC_URL": &c.PublicURL,
	}
	for k, p := range str {
		if v := os.Getenv(k); v != "" {
			*p = v
		}
	}
	dur := map[string]*time.Duration{
		"PDP_APPROVAL_TTL": &c.ApprovalTTL,
		"PDP_DENIAL_TTL":   &c.DenialTTL,
		"PDP_TASK_TTL":     &c.TaskTTL,
		"PDP_RETRY_AFTER":  &c.RetryAfter,
	}
	for k, p := range dur {
		v := os.Getenv(k)
		if v == "" {
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", k, err)
		}
		*p = d
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	return c, nil
}

func (c Config) AccessEvaluationEndpoint() string { return c.PublicURL + "/access/v1/evaluation" }
func (c Config) AccessRequestEndpoint() string    { return c.PublicURL + "/access/v1/requests" }
func (c Config) StatusEndpoint(taskID string) string {
	return c.PublicURL + "/access/v1/requests/" + taskID
}
func (c Config) CancelEndpoint(taskID string) string { return c.StatusEndpoint(taskID) + "/cancel" }
