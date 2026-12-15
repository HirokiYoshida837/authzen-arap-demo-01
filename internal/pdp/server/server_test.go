package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/server"
)

const approveMethod = "/demo.echo.v1.EchoService/EchoAllowWhenApproved"

type env struct {
	t   *testing.T
	now time.Time
	srv *server.Servers
	ts  *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, now: time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)}
	e.srv = server.New(config.Default(), func() time.Time { return e.now })
	h, err := e.srv.HTTPHandler(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(h)
	t.Cleanup(e.ts.Close)
	return e
}

type response struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func (e *env) do(method, path string, body any, headers ...string) response {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, r)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := response{status: res.StatusCode, header: res.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &out.body)
	return out
}

func evalBody(user, method string, approval any) map[string]any {
	b := map[string]any{
		"subject":  map[string]any{"type": "user", "id": user},
		"resource": map[string]any{"type": "grpc_method", "id": method},
		"action":   map[string]any{"name": "invoke"},
		"context":  map[string]any{},
	}
	if approval != nil {
		b["context"] = map[string]any{"approval": approval}
	}
	return b
}

// requestBody は拒否レスポンスから申請の本文を組み立てる（PEP と同じやり方）。
func requestBody(user, method string, denied response) map[string]any {
	ctx := denied.body["context"].(map[string]any)
	ar := ctx["access_request"].(map[string]any)
	b := evalBody(user, method, nil)
	b["context"] = map[string]any{"justification": "testing"}
	b["denial"] = map[string]any{
		"evaluation_id": ctx["evaluation_id"],
		"evaluated_at":  ctx["evaluated_at"],
		"expires_at":    ar["expires_at"],
		"reason":        ctx["reason"],
	}
	b["client"] = map[string]any{"id": "test"}
	return b
}

func approverCtx(user string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-user-id", user))
}

func get(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

func TestMetadata(t *testing.T) {
	e := newEnv(t)
	res := e.do("GET", "/.well-known/authzen-configuration", nil)
	if res.status != 200 {
		t.Fatalf("status = %d", res.status)
	}
	if res.body["access_request_endpoint"] != "http://localhost:8081/access/v1/requests" {
		t.Errorf("access_request_endpoint = %v", res.body["access_request_endpoint"])
	}
	if caps, _ := res.body["capabilities"].([]any); len(caps) != 1 || caps[0] != server.CapabilityAccessRequest {
		t.Errorf("capabilities = %v", res.body["capabilities"])
	}
}

func TestEvaluationWithoutApproval(t *testing.T) {
	e := newEnv(t)

	res := e.do("POST", "/access/v1/evaluation", evalBody("alice", "/demo.echo.v1.EchoService/EchoAlwaysAllow", nil))
	if res.body["decision"] != true {
		t.Errorf("always_allow: %s", res.raw)
	}

	res = e.do("POST", "/access/v1/evaluation", evalBody("alice", "/demo.echo.v1.EchoService/Unknown", nil))
	if res.body["decision"] != false || get(res.body, "context", "access_request") != nil {
		t.Errorf("unknown method must be a non-requestable denial: %s", res.raw)
	}

	res = e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, nil))
	if res.body["decision"] != false {
		t.Fatalf("decision must be false (and present): %s", res.raw)
	}
	if get(res.body, "context", "reason") != "approval_required" ||
		get(res.body, "context", "evaluation_id") == nil ||
		get(res.body, "context", "access_request", "expires_at") != "2026-12-15T01:15:00Z" {
		t.Errorf("requestable denial: %s", res.raw)
	}
}

func TestApprovalFlow(t *testing.T) {
	e := newEnv(t)

	// 1. 申請できる拒否
	denied := e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, nil))

	// 2. 申請 → 202 + Location
	body := requestBody("alice", approveMethod, denied)
	created := e.do("POST", "/access/v1/requests", body, "Idempotency-Key", "key-1")
	if created.status != http.StatusAccepted {
		t.Fatalf("create status = %d: %s", created.status, created.raw)
	}
	taskID, _ := get(created.body, "task", "id").(string)
	statusEndpoint, _ := get(created.body, "task", "status_endpoint").(string)
	if get(created.body, "task", "status") != "pending" || created.header.Get("Location") != statusEndpoint {
		t.Fatalf("created: %s location=%q", created.raw, created.header.Get("Location"))
	}
	if created.header.Get("Grpc-Metadata-X-Http-Code") != "" {
		t.Error("internal metadata leaked to HTTP headers")
	}

	// 同じ Idempotency-Key・同じ内容 → 同じタスク。内容が違えば duplicate_request
	again := e.do("POST", "/access/v1/requests", body, "Idempotency-Key", "key-1")
	if get(again.body, "task", "id") != taskID {
		t.Errorf("idempotent replay returned another task: %s", again.raw)
	}
	body2 := requestBody("alice", approveMethod, denied)
	body2["context"] = map[string]any{"justification": "different"}
	dup := e.do("POST", "/access/v1/requests", body2, "Idempotency-Key", "key-1")
	if dup.status != 409 || dup.body["type"] != "urn:openid:authzen:access-request:error:duplicate_request" ||
		dup.header.Get("Content-Type") != "application/problem+json" {
		t.Errorf("duplicate: %d %s", dup.status, dup.raw)
	}

	// 3. pending の間は Retry-After
	path := "/access/v1/requests/" + taskID
	pending := e.do("GET", path, nil)
	if get(pending.body, "task", "status") != "pending" || pending.header.Get("Retry-After") != "2" {
		t.Errorf("pending: %s retry-after=%q", pending.raw, pending.header.Get("Retry-After"))
	}

	// 4. 自己承認は拒否され、タスクは pending のまま
	_, err := e.srv.Approver.ApproveRequest(approverCtx("alice"), &authzenv1.ApproveRequestRequest{TaskId: taskID})
	if status.Code(err) != codes.PermissionDenied {
		t.Errorf("self-approval: err = %v", err)
	}
	list, err := e.srv.Approver.ListApproveRequests(approverCtx("bob"), &authzenv1.ListApproveRequestsRequest{})
	if err != nil || len(list.GetRequests()) != 1 || list.GetRequests()[0].GetJustification() != "testing" {
		t.Errorf("list: %v %v", list, err)
	}

	// 5. bob が承認
	e.now = e.now.Add(30 * time.Second)
	approved, err := e.srv.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: taskID, Comment: "ok"})
	if err != nil || approved.GetDecision().GetDecidedBy() != "bob" {
		t.Fatalf("approve: %v %v", approved, err)
	}
	if _, err := e.srv.Approver.DenyRequest(approverCtx("bob"), &authzenv1.DenyRequestRequest{TaskId: taskID}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("deny after approve: err = %v", err)
	}

	// 6. タスクは approved、result.approval 付き
	done := e.do("GET", path, nil)
	if get(done.body, "task", "status") != "approved" || get(done.body, "result", "mode") != "reevaluate" ||
		get(done.body, "result", "approval", "approved_until") != "2026-12-15T01:05:30Z" || done.header.Get("Retry-After") != "" {
		t.Fatalf("approved task: %s", done.raw)
	}
	approval := get(done.body, "result", "approval")

	// 7. 評価し直し → 許可
	res := e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, approval))
	if res.body["decision"] != true || get(res.body, "context", "approval", "id") != get(approval.(map[string]any), "id") {
		t.Errorf("reevaluation: %s", res.raw)
	}

	// 平文の approved_until を書き換えても、ストアの値で判定する
	forged := map[string]any{"id": get(approval.(map[string]any), "id"), "approved_until": "2099-01-01T00:00:00Z"}

	// 8. 別のユーザーが使い回す → out_of_scope + 新しい access_request
	res = e.do("POST", "/access/v1/evaluation", evalBody("carol", approveMethod, approval))
	if res.body["decision"] != false || get(res.body, "context", "reason") != "out_of_scope" ||
		get(res.body, "context", "next_action") != "request" || get(res.body, "context", "access_request") == nil {
		t.Errorf("out_of_scope: %s", res.raw)
	}

	// 9. 5 分を過ぎる → approval_expired
	e.now = e.now.Add(5 * time.Minute)
	res = e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, forged))
	if get(res.body, "context", "reason") != "approval_expired" || get(res.body, "context", "next_action") != "request" ||
		get(res.body, "context", "access_request") == nil {
		t.Errorf("approval_expired: %s", res.raw)
	}

	// 10. 存在しない承認 ID → approval_unverifiable
	res = e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, map[string]any{"id": "apr_forged", "approved_until": "2099-01-01T00:00:00Z"}))
	if get(res.body, "context", "reason") != "approval_unverifiable" || get(res.body, "context", "next_action") != "none" ||
		get(res.body, "context", "access_request") != nil {
		t.Errorf("approval_unverifiable: %s", res.raw)
	}
}

func TestDenyAndCancel(t *testing.T) {
	e := newEnv(t)
	newTask := func() string {
		denied := e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, nil))
		created := e.do("POST", "/access/v1/requests", requestBody("alice", approveMethod, denied))
		return get(created.body, "task", "id").(string)
	}

	// 却下
	id := newTask()
	if _, err := e.srv.Approver.DenyRequest(approverCtx("bob"), &authzenv1.DenyRequestRequest{TaskId: id}); err != nil {
		t.Fatal(err)
	}
	res := e.do("GET", "/access/v1/requests/"+id, nil)
	if get(res.body, "task", "status") != "denied" || res.body["result"] != nil {
		t.Errorf("denied: %s", res.raw)
	}

	// 取り消し（POST と DELETE）。終わったタスクは invalid_task_state
	id = newTask()
	res = e.do("POST", "/access/v1/requests/"+id+"/cancel", map[string]any{"reason": "no_longer_needed"})
	if res.status != 200 || get(res.body, "task", "status") != "cancelled" {
		t.Errorf("cancel: %d %s", res.status, res.raw)
	}
	res = e.do("DELETE", "/access/v1/requests/"+id+"/cancel", nil)
	if res.status != 409 || res.body["type"] != "urn:openid:authzen:access-request:error:invalid_task_state" {
		t.Errorf("cancel again: %d %s", res.status, res.raw)
	}

	// 存在しないタスク
	res = e.do("GET", "/access/v1/requests/tsk_unknown", nil)
	if res.status != 404 || res.body["type"] != "urn:openid:authzen:access-request:error:unknown_task" {
		t.Errorf("unknown: %d %s", res.status, res.raw)
	}

	// 保持期限切れ
	id = newTask()
	e.now = e.now.Add(25 * time.Hour)
	res = e.do("GET", "/access/v1/requests/"+id, nil)
	if res.status != 410 || res.body["type"] != "urn:openid:authzen:access-request:error:task_expired" {
		t.Errorf("task_expired: %d %s", res.status, res.raw)
	}
}

func TestRequestValidation(t *testing.T) {
	e := newEnv(t)
	denied := e.do("POST", "/access/v1/evaluation", evalBody("alice", approveMethod, nil))

	// 拒否と違う subject で申請 → invalid_denial_binding
	b := requestBody("alice", approveMethod, denied)
	b["subject"] = map[string]any{"type": "user", "id": "mallory"}
	res := e.do("POST", "/access/v1/requests", b)
	if res.status != 400 || res.body["type"] != "urn:openid:authzen:access-request:error:invalid_denial_binding" {
		t.Errorf("binding: %d %s", res.status, res.raw)
	}

	// 知らない evaluation_id → not_requestable
	b = requestBody("alice", approveMethod, denied)
	b["denial"].(map[string]any)["evaluation_id"] = "eval_unknown"
	res = e.do("POST", "/access/v1/requests", b)
	if res.status != 400 || res.body["type"] != "urn:openid:authzen:access-request:error:not_requestable" {
		t.Errorf("not_requestable: %d %s", res.status, res.raw)
	}

	// 拒否から 15 分過ぎて申請 → expired_denial
	e.now = e.now.Add(16 * time.Minute)
	res = e.do("POST", "/access/v1/requests", requestBody("alice", approveMethod, denied))
	if res.status != 410 || res.body["type"] != "urn:openid:authzen:access-request:error:expired_denial" {
		t.Errorf("expired_denial: %d %s", res.status, res.raw)
	}

	// 知らないメンバーは無視する（ARAP §17.5）
	b = requestBody("alice", approveMethod, denied)
	b["unknown_member"] = "x"
	e.now = e.now.Add(-16 * time.Minute)
	if res := e.do("POST", "/access/v1/requests", b); res.status != 202 {
		t.Errorf("unknown member: %d %s", res.status, res.raw)
	}
}
