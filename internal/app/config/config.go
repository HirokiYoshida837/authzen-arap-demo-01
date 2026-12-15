// Package config はデモ用アプリ（と PEP）の設定を環境変数から読む。
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// gRPC の待ち受けアドレス
	GRPCAddr string
	// HTTP（proxy 型 grpc-gateway）の待ち受けアドレス
	HTTPAddr string
	// PDP の HTTP の URL
	PDPURL string
	// 申請に入れる client.id
	ClientID string

	// 承認を待つ時間の上限
	WaitTimeout time.Duration
	// タスクの状態を確認する最初の間隔
	PollInitialInterval time.Duration
	// 確認間隔の倍率（exponential backoff）
	PollMultiplier float64
	// 確認間隔の上限
	PollMaxInterval time.Duration
}

func Default() Config {
	return Config{
		GRPCAddr:            ":50051",
		HTTPAddr:            ":8080",
		PDPURL:              "http://localhost:8081",
		ClientID:            "authzen-arap-demo-app",
		WaitTimeout:         60 * time.Second,
		PollInitialInterval: 2 * time.Second,
		PollMultiplier:      2,
		PollMaxInterval:     10 * time.Second,
	}
}

// FromEnv は既定値を環境変数で上書きした設定を返す。
func FromEnv() (Config, error) {
	c := Default()
	str := map[string]*string{
		"APP_GRPC_ADDR": &c.GRPCAddr,
		"APP_HTTP_ADDR": &c.HTTPAddr,
		"PDP_URL":       &c.PDPURL,
		"APP_CLIENT_ID": &c.ClientID,
	}
	for k, p := range str {
		if v := os.Getenv(k); v != "" {
			*p = v
		}
	}
	dur := map[string]*time.Duration{
		"PEP_WAIT_TIMEOUT":          &c.WaitTimeout,
		"PEP_POLL_INITIAL_INTERVAL": &c.PollInitialInterval,
		"PEP_POLL_MAX_INTERVAL":     &c.PollMaxInterval,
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
	if v := os.Getenv("PEP_POLL_MULTIPLIER"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 1 {
			return Config{}, fmt.Errorf("PEP_POLL_MULTIPLIER must be a number >= 1: %q", v)
		}
		c.PollMultiplier = f
	}
	c.PDPURL = strings.TrimRight(c.PDPURL, "/")
	return c, nil
}
