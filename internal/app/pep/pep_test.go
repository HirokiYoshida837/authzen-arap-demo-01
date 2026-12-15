package pep_test

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
	echov1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/demo/echo/v1"
	appconfig "github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/config"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/echo"
	"github.com/HirokiYoshida837/authzen-arap-demo-01/internal/app/pep"
	pdpconfig "github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/config"
	pdpserver "github.com/HirokiYoshida837/authzen-arap-demo-01/internal/pdp/server"
)

type env struct {
	t    *testing.T
	pdp  *pdpserver.Servers
	echo echov1.EchoServiceClient
}

func newEnv(t *testing.T, waitTimeout, approvalTTL time.Duration) *env {
	t.Helper()

	// PDP（本物）を httptest で起動する
	ts := httptest.NewUnstartedServer(nil)
	pcfg := pdpconfig.Default()
	pcfg.PublicURL = "http://" + ts.Listener.Addr().String()
	pcfg.ApprovalTTL = approvalTTL
	pcfg.RetryAfter = 0
	pdp := pdpserver.New(pcfg, time.Now)
	h, err := pdp.HTTPHandler(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = h
	ts.Start()
	t.Cleanup(ts.Close)

	// アプリの gRPC サーバー（PEP interceptor 付き）
	acfg := appconfig.Default()
	acfg.PDPURL = pcfg.PublicURL
	acfg.WaitTimeout = waitTimeout
	acfg.PollInitialInterval = 20 * time.Millisecond
	acfg.PollMaxInterval = 50 * time.Millisecond
	p := pep.New(acfg, pep.NewClient(acfg.PDPURL))
	g := grpc.NewServer(grpc.UnaryInterceptor(p.UnaryServerInterceptor()))
	echov1.RegisterEchoServiceServer(g, echo.Server{})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &env{t: t, pdp: pdp, echo: echov1.NewEchoServiceClient(conn)}
}

func userCtx(user string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "x-user-id", user)
}

func approverCtx(user string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-user-id", user))
}

func (e *env) call(user string) (string, error) {
	res, err := e.echo.EchoAllowWhenApproved(userCtx(user), &echov1.EchoAllowWhenApprovedRequest{})
	return res.GetMessage(), err
}

// callAsync は承認待ちになる呼び出しを別 goroutine で行う。
func (e *env) callAsync(user string) <-chan result {
	ch := make(chan result, 1)
	go func() {
		msg, err := e.call(user)
		ch <- result{msg, err}
	}()
	return ch
}

type result struct {
	msg string
	err error
}

// waitPending は pending の申請が n 件になるまで待ち、その一覧を返す。
func (e *env) waitPending(n int) []*authzenv1.PendingRequest {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, err := e.pdp.Approver.ListApproveRequests(approverCtx("bob"), &authzenv1.ListApproveRequestsRequest{})
		if err != nil {
			e.t.Fatal(err)
		}
		if len(list.GetRequests()) == n {
			return list.GetRequests()
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("pending requests did not become %d", n)
	return nil
}

func errorReason(err error) string {
	for _, d := range status.Convert(err).Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			return info.GetReason()
		}
	}
	return ""
}

func TestAlwaysAllowAndUnauthenticated(t *testing.T) {
	e := newEnv(t, time.Second, time.Minute)

	res, err := e.echo.EchoAlwaysAllow(userCtx("alice"), &echov1.EchoAlwaysAllowRequest{})
	if err != nil || res.GetMessage() != "hello alice from /demo.echo.v1.EchoService/EchoAlwaysAllow" {
		t.Errorf("always_allow: %q %v", res.GetMessage(), err)
	}
	_, err = e.echo.EchoAlwaysAllow(context.Background(), &echov1.EchoAlwaysAllowRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("no user: %v", err)
	}
}

func TestApproveThenReuseWithinTTL(t *testing.T) {
	e := newEnv(t, 3*time.Second, time.Minute)

	ch := e.callAsync("alice")
	reqs := e.waitPending(1)
	if reqs[0].GetSubject().GetId() != "alice" ||
		reqs[0].GetResource().GetId() != "/demo.echo.v1.EchoService/EchoAllowWhenApproved" {
		t.Fatalf("pending request: %v", reqs[0])
	}
	if _, err := e.pdp.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil || r.msg != "hello alice from /demo.echo.v1.EchoService/EchoAllowWhenApproved" {
		t.Fatalf("approved call: %q %v", r.msg, r.err)
	}

	// 承認の有効期間内は、申請なしで許可される
	msg, err := e.call("alice")
	if err != nil || !strings.HasPrefix(msg, "hello alice") {
		t.Errorf("reuse: %q %v", msg, err)
	}
	e.waitPending(0)
}

func TestDenied(t *testing.T) {
	e := newEnv(t, 3*time.Second, time.Minute)

	ch := e.callAsync("alice")
	reqs := e.waitPending(1)
	if _, err := e.pdp.Approver.DenyRequest(approverCtx("bob"), &authzenv1.DenyRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if status.Code(r.err) != codes.PermissionDenied || errorReason(r.err) != pep.ReasonApprovalDenied {
		t.Errorf("denied: %v", r.err)
	}
}

func TestTimeoutThenResume(t *testing.T) {
	e := newEnv(t, 300*time.Millisecond, time.Minute)

	// 1 回目: 誰も承認しないので時間切れ。タスク ID はエラーに入らない
	_, err := e.call("alice")
	if status.Code(err) != codes.PermissionDenied || errorReason(err) != pep.ReasonPending {
		t.Fatalf("timeout: %v", err)
	}
	if strings.Contains(status.Convert(err).String(), "tsk_") {
		t.Errorf("task id leaked to the user: %v", err)
	}
	reqs := e.waitPending(1)

	// 2 回目: 新しく申請せず、同じタスクを待ち直す
	ch := e.callAsync("alice")
	time.Sleep(50 * time.Millisecond)
	e.waitPending(1)
	if _, err := e.pdp.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; r.err != nil {
		t.Fatalf("resumed call: %v", r.err)
	}
}

func TestApprovalExpiredRequestsAgain(t *testing.T) {
	e := newEnv(t, 3*time.Second, 200*time.Millisecond)

	ch := e.callAsync("alice")
	reqs := e.waitPending(1)
	if _, err := e.pdp.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}

	// 承認の期限が切れたら、もう一度申請からやり直しになる
	time.Sleep(250 * time.Millisecond)
	ch = e.callAsync("alice")
	reqs = e.waitPending(1)
	if _, err := e.pdp.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}
}

func TestOtherUserNeedsOwnApproval(t *testing.T) {
	e := newEnv(t, 300*time.Millisecond, time.Minute)

	ch := e.callAsync("alice")
	reqs := e.waitPending(1)
	if _, err := e.pdp.Approver.ApproveRequest(approverCtx("bob"), &authzenv1.ApproveRequestRequest{TaskId: reqs[0].GetTaskId()}); err != nil {
		t.Fatal(err)
	}
	if r := <-ch; r.err != nil {
		t.Fatal(r.err)
	}

	// alice の承認は carol には効かない
	if _, err := e.call("carol"); errorReason(err) != pep.ReasonPending {
		t.Errorf("carol: %v", err)
	}
}
