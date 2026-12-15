// Package approver は承認者用の gRPC API（一覧・承認・却下）を実装する。
//
// 承認者向けの API は ARAP の範囲外（ARAP §1）。ARAP の外側にある承認ワークフローとして、
// このデモ独自の形で用意している。HTTP（gateway）には載せない。
//
// 本来は管理者ロールの人だけが承認できるべきだが、デモなので認証はしない。
// 承認者は gRPC metadata の x-user-id で自己申告する。
package approver

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/ars"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/store"
)

type Server struct {
	authzenv1.UnimplementedApproverServiceServer

	cfg   config.Config
	store *store.Store
	now   func() time.Time
}

func New(cfg config.Config, s *store.Store, now func() time.Time) *Server {
	return &Server{cfg: cfg, store: s, now: now}
}

// ListApproveRequests は pending の申請を、古い順に返す。
func (s *Server) ListApproveRequests(ctx context.Context, _ *authzenv1.ListApproveRequestsRequest) (*authzenv1.ListApproveRequestsResponse, error) {
	if _, err := approverID(ctx); err != nil {
		return nil, err
	}
	now := s.now()
	var tasks []store.Task
	_ = s.store.Do(func(d *store.Data) error {
		for _, t := range d.Tasks {
			if ars.Expire(t, now) || t.Status != store.StatusPending {
				continue
			}
			tasks = append(tasks, *t)
		}
		return nil
	})
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].CreatedAt.Before(tasks[j].CreatedAt) })

	resp := &authzenv1.ListApproveRequestsResponse{}
	for _, t := range tasks {
		resp.Requests = append(resp.Requests, &authzenv1.PendingRequest{
			TaskId:        t.ID,
			Subject:       t.Target.Subject,
			Resource:      t.Target.Resource,
			Action:        t.Target.Action,
			Justification: t.Justification,
			CreatedAt:     timestamppb.New(t.CreatedAt),
			ExpiresAt:     timestamppb.New(t.ExpiresAt),
		})
	}
	return resp, nil
}

// ApproveRequest は申請を承認し、承認（approval）を作る。
func (s *Server) ApproveRequest(ctx context.Context, req *authzenv1.ApproveRequestRequest) (*authzenv1.ApproveRequestResponse, error) {
	var approval store.Approval
	dec, err := s.decide(ctx, req.GetTaskId(), store.StatusApproved, req.GetComment(), func(d *store.Data, t *store.Task, now time.Time) {
		a := &store.Approval{
			ID:            store.NewID("apr"),
			TaskID:        t.ID,
			Target:        t.Target.Clone(),
			ApprovedAt:    now,
			ApprovedUntil: now.Add(s.cfg.ApprovalTTL),
		}
		d.Approvals[a.ID] = a
		t.ApprovalID = a.ID
		approval = *a
	})
	if err != nil {
		return nil, err
	}
	return &authzenv1.ApproveRequestResponse{
		Decision: dec,
		Approval: &authzenv1.Approval{
			Id:            approval.ID,
			ApprovedAt:    timestamppb.New(approval.ApprovedAt),
			ApprovedUntil: timestamppb.New(approval.ApprovedUntil),
		},
	}, nil
}

// DenyRequest は申請を却下する。
func (s *Server) DenyRequest(ctx context.Context, req *authzenv1.DenyRequestRequest) (*authzenv1.DenyRequestResponse, error) {
	dec, err := s.decide(ctx, req.GetTaskId(), store.StatusDenied, req.GetComment(), nil)
	if err != nil {
		return nil, err
	}
	return &authzenv1.DenyRequestResponse{Decision: dec}, nil
}

// decide は承認・却下の共通処理。承認者の適格性を確かめ、決定を記録する。
// onDecide はロックの中で、状態を変える直前に呼ばれる。
func (s *Server) decide(
	ctx context.Context, taskID, newStatus, comment string,
	onDecide func(d *store.Data, t *store.Task, now time.Time),
) (*authzenv1.ApprovalDecision, error) {
	approver, err := approverID(ctx)
	if err != nil {
		return nil, err
	}
	from := ""
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		from = p.Addr.String()
	}
	now := s.now()

	var dec store.Decision
	err = s.store.Do(func(d *store.Data) error {
		t := d.Tasks[taskID]
		if t == nil {
			return status.Error(codes.NotFound, "unknown task")
		}
		if ars.Expire(t, now) || t.Status != store.StatusPending {
			return status.Errorf(codes.FailedPrecondition, "the task is %s", t.Status)
		}
		// 承認者の適格性（ARAP §13.4.1）。このデモでは自己承認の禁止だけを確かめる。
		// 不適格な操作は承認として数えず、タスクは pending のまま残す。
		if approver == t.Target.Subject.GetId() {
			slog.Warn("ineligible approval attempt: self-approval",
				"task_id", t.ID, "approver", approver, "from", from)
			return status.Error(codes.PermissionDenied, "requesters cannot approve or deny their own requests")
		}

		if onDecide != nil {
			onDecide(d, t, now)
		}
		t.Status = newStatus
		t.Decision = &store.Decision{Status: newStatus, By: approver, At: now, From: from, Comment: comment}
		dec = *t.Decision
		return nil
	})
	if err != nil {
		return nil, err
	}

	slog.Info("access request decided",
		"task_id", taskID, "status", dec.Status, "by", dec.By, "from", dec.From, "comment", dec.Comment)
	return &authzenv1.ApprovalDecision{
		TaskId:      taskID,
		Status:      dec.Status,
		DecidedBy:   dec.By,
		DecidedAt:   timestamppb.New(dec.At),
		DecidedFrom: dec.From,
		Comment:     dec.Comment,
	}, nil
}

func approverID(ctx context.Context) (string, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("x-user-id"); len(v) > 0 && v[0] != "" {
		return v[0], nil
	}
	return "", status.Error(codes.Unauthenticated, "x-user-id metadata is required")
}
