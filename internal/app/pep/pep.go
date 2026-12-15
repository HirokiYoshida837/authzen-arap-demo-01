// Package pep はデモ用アプリの PEP（Policy Enforcement Point）。
// gRPC の unary interceptor として、ハンドラを呼ぶ前に PDP に評価してもらう。
//
// 「申請できる拒否」が返ったら、PEP が自動で申請を出し、承認されるまで待ってから評価し直す。
//
//	評価 ─▶ 拒否（access_request 付き）─▶ 申請 ─▶ タスクの状態を確認しながら待つ
//	  ▲                                                  │ approved
//	  └──────── context.approval を付けて評価し直す ◀────┘
package pep

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	mrand "math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/config"
)

const (
	subjectTypeUser    = "user"
	resourceTypeMethod = "grpc_method"
	actionInvoke       = "invoke"

	// 評価 → 申請 → 評価し直し、を繰り返す回数の上限（無限ループ防止）
	maxAttempts = 3
)

// next_action（ARAP §8.2）
const (
	nextRequest = "request"
	nextRetry   = "retry"
	nextNone    = "none"
)

// ユーザーに返すエラーの ErrorInfo.reason
const (
	ErrorDomain          = "authzen-arap-demo"
	ReasonNotPermitted   = "NOT_PERMITTED"
	ReasonApprovalDenied = "APPROVAL_DENIED"
	ReasonPending        = "APPROVAL_PENDING"
)

type PEP struct {
	cfg    config.Config
	client *Client

	mu sync.Mutex
	// (subject, method) → 承認。approved_until まで評価し直しに使う（ARAP §11.7）
	approvals map[string]*authzenv1.Approval
	// (subject, method) → 待っている途中のタスク。ユーザーには渡さない（ARAP §11.11）
	pending map[string]*pendingTask
}

type pendingTask struct {
	id             string
	statusEndpoint string
	expiresAt      time.Time
}

func New(cfg config.Config, client *Client) *PEP {
	return &PEP{
		cfg:       cfg,
		client:    client,
		approvals: map[string]*authzenv1.Approval{},
		pending:   map[string]*pendingTask{},
	}
}

// UnaryServerInterceptor は PEP を gRPC の interceptor として返す。
func (p *PEP) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		user := firstMetadata(ctx, "x-user-id")
		if user == "" {
			return nil, status.Error(codes.Unauthenticated, "X-User-Id header is required")
		}
		if err := p.authorize(ctx, user, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func (p *PEP) authorize(ctx context.Context, user, method string) error {
	deadline := time.Now().Add(p.cfg.WaitTimeout)
	key := user + "\x00" + method
	log := slog.With("subject", user, "method", method)

	for range maxAttempts {
		approval := p.getApproval(key)
		resp, err := p.client.Evaluate(ctx, evaluationRequest(user, method, approval))
		if err != nil {
			// 判断できないときは拒否する（fail closed）
			log.Error("pep: evaluation failed", "err", err)
			return status.Error(codes.Unavailable, "authorization service is unavailable")
		}
		c := resp.GetContext()
		log.Info("pep: evaluated", "with_approval", approval != nil, "decision", resp.GetDecision(),
			"reason", c.GetReason(), "next_action", c.GetNextAction())
		if resp.GetDecision() {
			return nil
		}

		next := resolveNextAction(c)
		if approval != nil && next != nextRetry {
			// 使えなくなった承認は捨てる
			p.deleteApproval(key)
		}
		switch next {
		case nextRetry:
			// grant_pending など。少し待って同じ評価をやり直す
			d := time.Duration(c.GetRetryAfter()) * time.Second
			if d <= 0 {
				d = p.cfg.PollInitialInterval
			}
			if time.Now().Add(d).After(deadline) {
				return denied(ReasonPending, "approval is pending", c.GetReason())
			}
			if err := sleep(ctx, d); err != nil {
				return status.FromContextError(err).Err()
			}
			continue
		case nextRequest:
			// 申請へ進む
		default:
			return denied(ReasonNotPermitted, "permission denied", c.GetReason())
		}

		approved, err := p.requestAndWait(ctx, log, key, user, method, c, deadline)
		if err != nil {
			return err
		}
		p.setApproval(key, approved)
		// ループの先頭で、承認を付けて評価し直す
	}
	return denied(ReasonNotPermitted, "permission denied", "")
}

// resolveNextAction は拒否に対して次に何をするかを決める（ARAP §11.8）。
func resolveNextAction(c *authzenv1.EvaluationResponseContext) string {
	next := c.GetNextAction()
	if next != nextRequest && next != nextRetry && next != nextNone {
		// next_action が無い・知らない値なら、reason の既定値に従う
		switch c.GetReason() {
		case "approval_expired", "out_of_scope":
			next = nextRequest
		case "grant_pending":
			next = nextRetry
		case "policy_denied", "approval_unverifiable":
			next = nextNone
		default:
			// それも分からなければ access_request の有無で決める
			next = nextNone
			if c.GetAccessRequest() != nil {
				next = nextRequest
			}
		}
	}
	// access_request が無ければ申請はできない
	if next == nextRequest && c.GetAccessRequest() == nil {
		return nextNone
	}
	return next
}

// requestAndWait は申請を出し（待っている途中のタスクがあればそれを使い）、決着するまで待つ。
// 承認されたら承認を返す。それ以外はユーザーに返すエラーを返す。
func (p *PEP) requestAndWait(ctx context.Context, log *slog.Logger, key, user, method string,
	c *authzenv1.EvaluationResponseContext, deadline time.Time,
) (*authzenv1.Approval, error) {
	task := p.getPending(key)
	if task != nil {
		log.Info("pep: resuming wait for existing access request", "task_id", task.id)
	} else {
		resp, err := p.submit(ctx, user, method, c)
		if err != nil {
			log.Error("pep: access request failed", "err", err)
			var pe *ProblemError
			if errors.As(err, &pe) {
				return nil, denied(ReasonNotPermitted, "access request was rejected", pe.Code())
			}
			return nil, status.Error(codes.Unavailable, "authorization service is unavailable")
		}
		t := resp.GetTask()
		log.Info("pep: access request submitted", "task_id", t.GetId(), "status", t.GetStatus())
		// 同期で終わることもある（201 Created、ARAP §11.4）
		if t.GetStatus() != "pending" {
			return p.finish(key, log, t, resp.GetResult())
		}
		if err := p.client.CheckOrigin(ctx, t.GetStatusEndpoint()); err != nil {
			return nil, denied(ReasonNotPermitted, "access request was rejected", "untrusted_status_endpoint")
		}
		task = &pendingTask{id: t.GetId(), statusEndpoint: t.GetStatusEndpoint(), expiresAt: t.GetExpiresAt().AsTime()}
		p.setPending(key, task)
	}
	return p.wait(ctx, log, key, task, deadline)
}

// submit は拒否の内容をそのまま添えて申請を出す（ARAP §11.3）。
func (p *PEP) submit(ctx context.Context, user, method string, c *authzenv1.EvaluationResponseContext) (*authzenv1.CreateAccessRequestResponse, error) {
	md, err := p.client.Metadata(ctx)
	if err != nil {
		return nil, err
	}
	ar := c.GetAccessRequest()
	endpoint := md.GetAccessRequestEndpoint()
	if ar.GetEndpoint() != "" {
		// 拒否で渡された URL は、メタデータと同じ origin のときだけ使う（ARAP §11.2）
		if err := p.client.CheckOrigin(ctx, ar.GetEndpoint()); err != nil {
			return nil, err
		}
		endpoint = ar.GetEndpoint()
	}
	req := &authzenv1.CreateAccessRequestRequest{
		Subject:  subject(user),
		Resource: resource(method),
		Action:   action(),
		Context:  &authzenv1.AccessRequestContext{Justification: justification(ctx)},
		Denial: &authzenv1.Denial{
			ExpiresAt:    ar.GetExpiresAt(),
			EvaluationId: c.GetEvaluationId(),
			BindingToken: ar.GetBindingToken(),
			EvaluatedAt:  c.GetEvaluatedAt(),
			Reason:       c.GetReason(),
			Template:     ar.GetTemplate(),
		},
		Client: &authzenv1.Client{Id: p.cfg.ClientID},
	}
	return p.client.CreateAccessRequest(ctx, endpoint, req, randomKey())
}

// wait はタスクの状態を確認しながら、決着するか時間切れになるまで待つ（ARAP §11.5）。
// 間隔は exponential backoff + ジッター。Retry-After があればそれより早くは確認しない。
func (p *PEP) wait(ctx context.Context, log *slog.Logger, key string, task *pendingTask, deadline time.Time) (*authzenv1.Approval, error) {
	interval := p.cfg.PollInitialInterval
	for {
		var retryAfter time.Duration
		resp, ra, err := p.client.GetTask(ctx, task.statusEndpoint)
		switch {
		case err == nil:
			retryAfter = ra
			st := resp.GetTask().GetStatus()
			log.Info("pep: task status", "task_id", task.id, "status", st)
			if st != "pending" {
				return p.finish(key, log, resp.GetTask(), resp.GetResult())
			}
		case ctx.Err() != nil:
			return nil, status.FromContextError(ctx.Err()).Err()
		default:
			var pe *ProblemError
			if errors.As(err, &pe) && (pe.Code() == "unknown_task" || pe.Code() == "task_expired") {
				p.deletePending(key)
				return nil, denied(ReasonApprovalDenied, "access request is no longer available", pe.Code())
			}
			// 一時的な失敗かもしれないので、時間切れまでは確認を続ける
			log.Warn("pep: task status failed", "task_id", task.id, "err", err)
		}

		// タスクの期限を過ぎたら待たない（ARAP §11.5）
		now := time.Now()
		if !now.Before(task.expiresAt) {
			p.deletePending(key)
			return nil, denied(ReasonApprovalDenied, "access request expired", "expired")
		}
		remaining := deadline.Sub(now)
		if remaining <= 0 {
			return nil, pendingError()
		}
		d := jitter(interval)
		if retryAfter > d {
			d = retryAfter
		}
		if d > remaining {
			// Retry-After より前には確認しない。残り時間を待って時間切れにする
			if retryAfter > remaining {
				if err := sleep(ctx, remaining); err != nil {
					return nil, status.FromContextError(err).Err()
				}
				return nil, pendingError()
			}
			d = remaining
		}
		if err := sleep(ctx, d); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		interval = min(time.Duration(float64(interval)*p.cfg.PollMultiplier), p.cfg.PollMaxInterval)
	}
}

// finish は決着したタスクを処理する。
func (p *PEP) finish(key string, log *slog.Logger, t *authzenv1.Task, r *authzenv1.Result) (*authzenv1.Approval, error) {
	p.deletePending(key)
	// approved で、知っている mode（reevaluate）で、承認が入っているときだけ承認として扱う（ARAP §11.4, §11.6）
	if t.GetStatus() == "approved" && r.GetMode() == "reevaluate" && r.GetApproval().GetId() != "" {
		log.Info("pep: access request approved", "task_id", t.GetId(),
			"approved_until", r.GetApproval().GetApprovedUntil().AsTime())
		return r.GetApproval(), nil
	}
	// denied / cancelled / expired / failed、知らない status や mode は承認されていないとして扱う
	log.Info("pep: access request not approved", "task_id", t.GetId(), "status", t.GetStatus())
	return nil, denied(ReasonApprovalDenied, "access request was not approved", t.GetStatus())
}

func (p *PEP) getApproval(key string) *authzenv1.Approval {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.approvals[key]
	if a == nil {
		return nil
	}
	// approved_until を過ぎた承認は使わない（ARAP §11.7）
	if !time.Now().Before(a.GetApprovedUntil().AsTime()) {
		delete(p.approvals, key)
		return nil
	}
	return a
}

func (p *PEP) setApproval(key string, a *authzenv1.Approval) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.approvals[key] = a
}

func (p *PEP) deleteApproval(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.approvals, key)
}

func (p *PEP) getPending(key string) *pendingTask {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pending[key]
}

func (p *PEP) setPending(key string, t *pendingTask) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pending[key] = t
}

func (p *PEP) deletePending(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.pending, key)
}

func evaluationRequest(user, method string, approval *authzenv1.Approval) *authzenv1.EvaluationRequest {
	req := &authzenv1.EvaluationRequest{
		Subject:  subject(user),
		Resource: resource(method),
		Action:   action(),
	}
	if approval != nil {
		// 受け取った承認をそのまま入れる。初回の evaluation_id は入れない
		req.Context = &authzenv1.EvaluationRequestContext{Approval: approval}
	}
	return req
}

func subject(user string) *authzenv1.Subject {
	return &authzenv1.Subject{Type: subjectTypeUser, Id: user}
}

func resource(method string) *authzenv1.Resource {
	return &authzenv1.Resource{Type: resourceTypeMethod, Id: method}
}

func action() *authzenv1.Action {
	return &authzenv1.Action{Name: actionInvoke}
}

// denied は PERMISSION_DENIED に ErrorInfo を付けたエラーを返す。
// タスク ID などのタスクの場所は入れない（ARAP §11.11）。
func denied(reason, msg, detail string) error {
	st := status.New(codes.PermissionDenied, msg)
	info := &errdetails.ErrorInfo{Reason: reason, Domain: ErrorDomain}
	if detail != "" {
		info.Metadata = map[string]string{"detail": detail}
	}
	if s, err := st.WithDetails(info); err == nil {
		st = s
	}
	return st.Err()
}

func pendingError() error {
	return denied(ReasonPending, "approval is pending", "")
}

func jitter(d time.Duration) time.Duration {
	// ±20%
	return time.Duration(float64(d) * (0.8 + 0.4*mrand.Float64()))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// justification は metadata x-justification（URL エンコード済み）を取り出す。
// app の HTTP 側で URL エンコードしている（cmd/app の encodeJustification）。
func justification(ctx context.Context) string {
	raw := firstMetadata(ctx, "x-justification")
	v, err := url.QueryUnescape(raw)
	if err != nil {
		v = raw
	}
	// JSON に入れられない不正な UTF-8 は置き換える
	return strings.ToValidUTF8(v, "\uFFFD")
}

func randomKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func firstMetadata(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}
