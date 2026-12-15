// Package ars は ARAP の Access Request Service（申請・タスクの状態・取り消し）を実装する。
//
// PDP と同じプロセスで動き、拒否と申請の結び付けはストアの evaluation_id で確かめる。
package ars

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/httpx"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/problem"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/store"
)

// ModeReevaluate は base profile で唯一の result.mode（ARAP §8）。
const ModeReevaluate = "reevaluate"

type Server struct {
	authzenv1.UnimplementedAccessRequestServiceServer

	cfg   config.Config
	store *store.Store
	now   func() time.Time
}

func New(cfg config.Config, s *store.Store, now func() time.Time) *Server {
	return &Server{cfg: cfg, store: s, now: now}
}

// CreateAccessRequest は申請を受け付け、pending のタスクを作る（ARAP §6, §13.2）。
func (s *Server) CreateAccessRequest(ctx context.Context, req *authzenv1.CreateAccessRequestRequest) (*authzenv1.CreateAccessRequestResponse, error) {
	if req.GetSubject() == nil || req.GetResource() == nil || req.GetAction() == nil {
		return nil, status.Error(codes.InvalidArgument, "subject, resource and action are required")
	}
	if req.GetDenial() == nil || req.GetDenial().GetExpiresAt() == nil {
		return nil, status.Error(codes.InvalidArgument, "denial.expires_at is required")
	}
	idemKey := firstMetadata(ctx, "idempotency-key")
	bodyHash, err := hashRequest(req)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	now := s.now()
	target := store.Target{Subject: req.GetSubject(), Resource: req.GetResource(), Action: req.GetAction()}

	var task store.Task
	err = s.store.Do(func(d *store.Data) error {
		// 同じ Idempotency-Key・同じ内容なら既存のタスクを返す（ARAP §13.2.3）
		if idemKey != "" {
			if e := d.Idempotency[idemKey]; e != nil {
				if e.BodyHash != bodyHash {
					return problem.New(problem.DuplicateRequest, "the Idempotency-Key was already used with a different request body")
				}
				if t := d.Tasks[e.TaskID]; t != nil {
					task = *t
					return nil
				}
			}
		}

		// 拒否との結び付けを確かめる（ARAP §13.2.1）
		evalID := req.GetDenial().GetEvaluationId()
		if evalID == "" {
			// このデモは binding_token を発行しないので、evaluation_id が必須
			return problem.New(problem.InvalidDenialBinding, "denial.evaluation_id is required")
		}
		ev := d.Evaluations[evalID]
		if ev == nil || !ev.Requestable {
			return problem.New(problem.NotRequestable, "the denial is not requestable")
		}
		if !ev.Target.Equal(target) {
			return problem.New(problem.InvalidDenialBinding, "subject, resource or action does not match the denied evaluation")
		}
		// 期限はリクエストの denial.expires_at ではなく、記録した値で判定する
		if !now.Before(ev.ExpiresAt) {
			return problem.New(problem.ExpiredDenial, "the denial bound to evaluation "+evalID+" expired at "+ev.ExpiresAt.UTC().Format(time.RFC3339))
		}

		t := &store.Task{
			ID:            store.NewID("tsk"),
			Status:        store.StatusPending,
			Target:        target.Clone(),
			Justification: req.GetContext().GetJustification(),
			Denial:        proto.CloneOf(req.GetDenial()),
			Client:        proto.CloneOf(req.GetClient()),
			CreatedAt:     now,
			ExpiresAt:     now.Add(s.cfg.TaskTTL),
		}
		d.Tasks[t.ID] = t
		if idemKey != "" {
			d.Idempotency[idemKey] = &store.IdempotencyEntry{BodyHash: bodyHash, TaskID: t.ID}
		}
		task = *t
		return nil
	})
	if err != nil {
		return nil, err
	}

	// 202 Accepted、Location は status_endpoint（ARAP §6.2）
	httpx.SetStatusCode(ctx, http.StatusAccepted)
	httpx.SetLocation(ctx, s.cfg.StatusEndpoint(task.ID))
	return &authzenv1.CreateAccessRequestResponse{Task: s.taskProto(task)}, nil
}

// GetTask はタスクの状態を返す（ARAP §7.3）。
func (s *Server) GetTask(ctx context.Context, req *authzenv1.GetTaskRequest) (*authzenv1.GetTaskResponse, error) {
	now := s.now()
	var (
		task     store.Task
		approval *store.Approval
	)
	err := s.store.Do(func(d *store.Data) error {
		t, err := lookupTask(d, req.GetTaskId(), now)
		if err != nil {
			return err
		}
		task = *t
		if a := d.Approvals[t.ApprovalID]; a != nil {
			c := *a
			approval = &c
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.setRetryAfter(ctx, task)
	resp := &authzenv1.GetTaskResponse{Task: s.taskProto(task)}
	// approved のときは result が必須（ARAP §13.3）
	if task.Status == store.StatusApproved && approval != nil {
		resp.Result = &authzenv1.Result{
			Mode: ModeReevaluate,
			Approval: &authzenv1.Approval{
				Id:            approval.ID,
				ApprovedAt:    timestamppb.New(approval.ApprovedAt),
				ApprovedUntil: timestamppb.New(approval.ApprovedUntil),
			},
		}
	}
	return resp, nil
}

// CancelTask は pending のタスクを取り消す（ARAP §15）。
func (s *Server) CancelTask(_ context.Context, req *authzenv1.CancelTaskRequest) (*authzenv1.CancelTaskResponse, error) {
	now := s.now()
	var task store.Task
	err := s.store.Do(func(d *store.Data) error {
		t, err := lookupTask(d, req.GetTaskId(), now)
		if err != nil {
			return err
		}
		if t.Status != store.StatusPending {
			return problem.New(problem.InvalidTaskState, "the task is already "+t.Status)
		}
		t.Status = store.StatusCancelled
		t.Decision = &store.Decision{
			Status:  store.StatusCancelled,
			At:      now,
			Reason:  req.GetReason(),
			Comment: req.GetComment(),
		}
		task = *t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &authzenv1.CancelTaskResponse{Task: s.taskProto(task)}, nil
}

// lookupTask はタスクを探す。保持期限を過ぎたものは task_expired（ARAP §13.3）。
func lookupTask(d *store.Data, id string, now time.Time) (*store.Task, error) {
	t := d.Tasks[id]
	if t == nil {
		return nil, problem.New(problem.UnknownTask, "unknown task")
	}
	if Expire(t, now) {
		return nil, problem.New(problem.TaskExpired, "the task expired at "+t.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return t, nil
}

// Expire は保持期限を過ぎたタスクを expired にし、過ぎていれば true を返す。
// pending のまま期限を過ぎたタスクは expired に遷移する（ARAP §7.2）。
func Expire(t *store.Task, now time.Time) bool {
	if now.Before(t.ExpiresAt) {
		return false
	}
	if t.Status == store.StatusPending {
		t.Status = store.StatusExpired
	}
	return true
}

func (s *Server) taskProto(t store.Task) *authzenv1.Task {
	return &authzenv1.Task{
		Id:             t.ID,
		Status:         t.Status,
		StatusEndpoint: s.cfg.StatusEndpoint(t.ID),
		ExpiresAt:      timestamppb.New(t.ExpiresAt),
		Display:        &authzenv1.Display{Title: displayTitle(t.Status)},
		Links:          &authzenv1.Links{Cancel: s.cfg.CancelEndpoint(t.ID)},
	}
}

func displayTitle(st string) string {
	switch st {
	case store.StatusPending:
		return "承認者に承認を依頼しました"
	case store.StatusApproved:
		return "承認されました"
	case store.StatusDenied:
		return "却下されました"
	case store.StatusCancelled:
		return "取り消されました"
	case store.StatusExpired:
		return "期限切れです"
	default:
		return ""
	}
}

func (s *Server) setRetryAfter(ctx context.Context, t store.Task) {
	if t.Status == store.StatusPending && s.cfg.RetryAfter > 0 {
		httpx.SetRetryAfter(ctx, int(math.Ceil(s.cfg.RetryAfter.Seconds())))
	}
}

// hashRequest は冪等性の判定に使う、リクエスト本文のハッシュを返す。
func hashRequest(req *authzenv1.CreateAccessRequestRequest) (string, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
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
