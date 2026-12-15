// Package policy は AuthZEN Access Evaluation API（ARAP の拡張込み）を実装する。
//
// 承認が必要かどうかは、デモ用アプリの proto に付けたカスタムアノテーション
// require_approve を protoregistry から読んで判断する。
package policy

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	optionsv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/demo/options/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/store"

	// デモ用アプリの生成コードを import して、メソッドの定義（とアノテーション）を
	// protoregistry.GlobalFiles に登録させる。
	_ "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/demo/echo/v1"
)

const (
	SubjectTypeUser    = "user"
	ResourceTypeMethod = "grpc_method"
	ActionInvoke       = "invoke"
)

// 拒否の理由
const (
	// 初回の「申請できる拒否」（デモ独自の値）
	ReasonApprovalRequired = "approval_required"
	// 申請もできない拒否（デモ独自の値）
	ReasonNotPermitted = "not_permitted"
	// 評価し直しの拒否（ARAP §8.2）
	ReasonApprovalExpired      = "approval_expired"
	ReasonOutOfScope           = "out_of_scope"
	ReasonApprovalUnverifiable = "approval_unverifiable"
)

// next_action（ARAP §8.2）
const (
	NextActionRequest = "request"
	NextActionNone    = "none"
)

type Server struct {
	authzenv1.UnimplementedAccessEvaluationServiceServer

	cfg   config.Config
	store *store.Store
	now   func() time.Time
}

func New(cfg config.Config, s *store.Store, now func() time.Time) *Server {
	return &Server{cfg: cfg, store: s, now: now}
}

func (s *Server) Evaluation(_ context.Context, req *authzenv1.EvaluationRequest) (*authzenv1.EvaluationResponse, error) {
	if req.GetSubject().GetId() == "" || req.GetResource().GetId() == "" || req.GetAction().GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "subject.id, resource.id and action.name are required")
	}
	now := s.now()
	target := store.Target{Subject: req.GetSubject(), Resource: req.GetResource(), Action: req.GetAction()}

	// 1. 現在のポリシー。承認があっても毎回評価する（ARAP §12.3）
	if req.GetResource().GetType() != ResourceTypeMethod || req.GetAction().GetName() != ActionInvoke {
		return deny(ReasonNotPermitted, now), nil
	}
	requireApprove, err := RequireApprove(req.GetResource().GetId())
	if err != nil {
		// 登録されていないメソッドは拒否する（申請もできない）
		return deny(ReasonNotPermitted, now), nil
	}
	if !requireApprove {
		return permit(), nil
	}

	// 2. 評価し直し（context.approval 付き）
	if a := req.GetContext().GetApproval(); a != nil {
		return s.verifyApproval(a, target, now)
	}

	// 3. 初回は「申請できる拒否」を返す
	return s.requestableDenial(target, ReasonApprovalRequired, "", now)
}

// verifyApproval は context.approval を検証する（ARAP §12.3）。
// approval.id を知っているだけでは許可しない。ストアの記録と結び付けて確かめる。
func (s *Server) verifyApproval(a *authzenv1.Approval, target store.Target, now time.Time) (*authzenv1.EvaluationResponse, error) {
	var (
		found    *store.Approval
		taskOK   bool
		approval store.Approval
	)
	_ = s.store.Do(func(d *store.Data) error {
		found = d.Approvals[a.GetId()]
		if found == nil {
			return nil
		}
		approval = *found
		t := d.Tasks[found.TaskID]
		taskOK = t != nil && t.Status == store.StatusApproved && t.ApprovalID == found.ID
		return nil
	})

	// 1, 2: 承認がストアにあり、承認済みのタスクに結び付いている
	if found == nil || !taskOK {
		return denyWithNextAction(ReasonApprovalUnverifiable, NextActionNone, now), nil
	}
	// 3: 期限はリクエストの approved_until ではなくストアの値で判定する（ARAP §12.3.1）
	if !now.Before(approval.ApprovedUntil) {
		return s.requestableDenial(target, ReasonApprovalExpired, NextActionRequest, now)
	}
	// 4: 承認の範囲は subject / resource / action の完全一致（ARAP §12.3.4）
	if !approval.Target.Equal(target) {
		return s.requestableDenial(target, ReasonOutOfScope, NextActionRequest, now)
	}

	resp := permit()
	resp.Context = &authzenv1.EvaluationResponseContext{
		Approval: &authzenv1.Approval{
			Id:            approval.ID,
			ApprovedUntil: timestamppb.New(approval.ApprovedUntil),
		},
	}
	return resp, nil
}

// requestableDenial は評価を記録し、context.access_request 付きの拒否を返す。
func (s *Server) requestableDenial(target store.Target, reason, nextAction string, now time.Time) (*authzenv1.EvaluationResponse, error) {
	ev := &store.Evaluation{
		ID:          store.NewID("eval"),
		Target:      target.Clone(),
		Requestable: true,
		EvaluatedAt: now,
		ExpiresAt:   now.Add(s.cfg.DenialTTL),
	}
	_ = s.store.Do(func(d *store.Data) error {
		d.Evaluations[ev.ID] = ev
		return nil
	})

	resp := denyWithNextAction(reason, nextAction, now)
	resp.Context.EvaluationId = ev.ID
	resp.Context.AccessRequest = &authzenv1.AccessRequestInfo{
		ExpiresAt: timestamppb.New(ev.ExpiresAt),
		Endpoint:  s.cfg.AccessRequestEndpoint(),
		Display: &authzenv1.Display{
			Title:        "承認が必要です",
			Description:  "この API の呼び出しには、承認者の承認が必要です。",
			CallToAction: "承認を申請する",
		},
	}
	return resp, nil
}

func permit() *authzenv1.EvaluationResponse {
	return &authzenv1.EvaluationResponse{Decision: proto.Bool(true)}
}

func deny(reason string, now time.Time) *authzenv1.EvaluationResponse {
	return denyWithNextAction(reason, "", now)
}

func denyWithNextAction(reason, nextAction string, now time.Time) *authzenv1.EvaluationResponse {
	return &authzenv1.EvaluationResponse{
		Decision: proto.Bool(false),
		Context: &authzenv1.EvaluationResponseContext{
			Reason:      reason,
			NextAction:  nextAction,
			EvaluatedAt: timestamppb.New(now),
		},
	}
}

// RequireApprove は gRPC のフルメソッド名（"/pkg.Service/Method"）から、
// そのメソッドの require_approve アノテーションを読む。
func RequireApprove(fullMethod string) (bool, error) {
	name, ok := strings.CutPrefix(fullMethod, "/")
	if !ok {
		return false, errors.New("full method name must start with '/'")
	}
	name = strings.Replace(name, "/", ".", 1)
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return false, err
	}
	md, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return false, errors.New("not a method: " + fullMethod)
	}
	opts, ok := md.Options().(*descriptorpb.MethodOptions)
	if !ok || opts == nil {
		return false, nil
	}
	a, _ := proto.GetExtension(opts, optionsv1.E_Authz).(*optionsv1.AuthzOptions)
	return a.GetRequireApprove(), nil
}
