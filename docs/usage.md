# 使い方

デモを手元で動かす手順です。コマンドは bash で書いています。

- [準備](#準備)
- [1. PDP を起動する](#1-pdp-を起動する)
- [2. app を起動する](#2-app-を起動する)
- [3. app にリクエストを送る](#3-app-にリクエストを送る)
- [4. 承認者として操作する（gRPC）](#4-承認者として操作するgrpc)
- [5. 通しで試す](#5-通しで試す)
- [6. ログを見る](#6-ログを見る)
- [困ったとき](#困ったとき)

## 準備

| ツール | 用途 | 入れ方 |
| --- | --- | --- |
| Go 1.27 以降 | PDP / app の起動 | <https://go.dev/dl/> |
| curl | app（HTTP）へのリクエスト | OS 標準のもの |
| grpcurl | 承認者用 gRPC の呼び出し | 下の「grpcurl を用意する」 |
| jq（任意） | JSON から値を取り出す | <https://jqlang.org/> |

### grpcurl を用意する

どちらかの方法で用意します。

**インストールする場合**

```bash
go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest
grpcurl --version
```

`go install` は `$(go env GOBIN)`（未設定なら `$(go env GOPATH)/bin`）にインストールします。`grpcurl: command not found` になるときは、そのディレクトリが `PATH` に入っているか確かめてください。

```bash
export PATH="$PATH:$(go env GOPATH)/bin"
```

**インストールしない場合（go run）**

`grpcurl` の代わりに `go run` で実行できます。初回はダウンロードとビルドに少し時間がかかり、2 回目からはキャッシュが使われます。

```bash
go run github.com/fullstorydev/grpcurl/cmd/grpcurl@latest -plaintext -H 'x-user-id: bob' \
  localhost:50061 authzen.v1.ApproverService/ListApproveRequests
```

毎回書くのは長いので、関数にしておくと、以降の手順の `grpcurl ...` をそのまま使えます。

```bash
grpcurl() { go run github.com/fullstorydev/grpcurl/cmd/grpcurl@latest "$@"; }
```

端末を 3 つ使います。

| 端末 | 役割 |
| --- | --- |
| A | PDP を動かす |
| B | app を動かす |
| C | リクエストを送る人（alice）と承認者（bob）の操作 |

コマンドはすべてリポジトリの直下で実行します。

## 1. PDP を起動する

端末 A で実行します。

```bash
go run ./cmd/pdp
```

次のログが出れば起動しています。

```
time=... level=INFO msg="pdp started" grpc=:50061 http=:8081 public_url=http://localhost:8081 approval_ttl=5m0s denial_ttl=15m0s task_ttl=24h0m0s
```

| 待ち受け | 用途 |
| --- | --- |
| HTTP `:8081` | AuthZEN / ARAP の API（app の PEP が呼ぶ） |
| gRPC `:50061` | 承認者用 API（`ApproverService`）。上の API も gRPC で呼べる |

### 設定を変えて起動する

環境変数で変えられます。

```bash
# 承認の有効期間を 1 分にする（期限切れを試すとき）
PDP_APPROVAL_TTL=1m go run ./cmd/pdp
```

| 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `PDP_APPROVAL_TTL` | `5m` | 承認の有効期間 |
| `PDP_DENIAL_TTL` | `15m` | 拒否から申請できる期限 |
| `PDP_TASK_TTL` | `24h` | タスクの保持期限 |
| `PDP_RETRY_AFTER` | `2s` | pending のタスクに付ける `Retry-After` |
| `PDP_GRPC_ADDR` | `:50061` | gRPC の待ち受け |
| `PDP_HTTP_ADDR` | `:8081` | HTTP の待ち受け |
| `PDP_PUBLIC_URL` | `http://localhost:8081` | レスポンスに入れる URL の基点。`PDP_HTTP_ADDR` を変えたら合わせて変える |
| `LOG_FORMAT` | `text` | ログの形式。`text` または `json`（→ [6. ログを見る](#6-ログを見る)） |

止めるときは `Ctrl+C` を押します。データはインメモリなので、止めると申請や承認はすべて消えます。

## 2. app を起動する

端末 B で実行します。PDP を先に起動しておいてください。

```bash
go run ./cmd/app
```

次のログが出れば起動しています。

```
time=... level=INFO msg="app started" grpc=:50051 http=:8080 pdp=http://localhost:8081 wait_timeout=1m0s poll_initial=2s poll_multiplier=2 poll_max=10s
```

| 待ち受け | 用途 |
| --- | --- |
| HTTP `:8080` | grpc-gateway（proxy 型）。curl で叩くのはここ |
| gRPC `:50051` | app 本体（PEP interceptor 付き） |

### 設定を変えて起動する

```bash
# 待ち時間を 10 秒にする（時間切れを試すとき）
PEP_WAIT_TIMEOUT=10s go run ./cmd/app
```

| 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `PEP_WAIT_TIMEOUT` | `60s` | PEP が承認を待つ時間の上限 |
| `PEP_POLL_INITIAL_INTERVAL` | `2s` | タスクの状態を確認する最初の間隔 |
| `PEP_POLL_MULTIPLIER` | `2` | 確認間隔の倍率（±20% のジッター付き） |
| `PEP_POLL_MAX_INTERVAL` | `10s` | 確認間隔の上限 |
| `PDP_URL` | `http://localhost:8081` | PDP の URL |
| `APP_GRPC_ADDR` | `:50051` | gRPC の待ち受け |
| `APP_HTTP_ADDR` | `:8080` | HTTP の待ち受け |
| `LOG_FORMAT` | `text` | ログの形式。`text` または `json`（→ [6. ログを見る](#6-ログを見る)） |

app のログには、PEP が何をしたか（評価、申請、状態確認、承認）と、届いたリクエストの中身が出ます。見方は [6. ログを見る](#6-ログを見る) にまとめています。

## 3. app にリクエストを送る

端末 C で実行します。呼び出し元は `X-User-Id` ヘッダーで指定します。認証はしないので、好きな名前を使えます。

| ヘッダー | 必須 | 内容 |
| --- | --- | --- |
| `X-User-Id` | 必須 | 呼び出し元のユーザー。AuthZEN の `subject.id` になる |
| `X-Justification` | 任意 | 申請の理由。承認者の一覧に表示される |

### 承認が要らない API

```bash
curl -H 'X-User-Id: alice' localhost:8080/v1/echo/always_allow
```

```json
{"message":"hello alice from /demo.echo.v1.EchoService/EchoAlwaysAllow"}
```

### 承認が要る API

```bash
curl -H 'X-User-Id: alice' -H 'X-Justification: 動作確認' \
  localhost:8080/v1/echo/allow_when_approved
```

このリクエストは**すぐには返りません**。PEP が自動で申請を出し、承認されるまで（最大 60 秒）待ちます。待っている間に、[4. 承認者として操作する](#4-承認者として操作するgrpc)で承認してください。

結果は次のどれかになります。

| 結果 | HTTP | レスポンス |
| --- | --- | --- |
| 承認された | 200 | `{"message":"hello alice from /demo.echo.v1.EchoService/EchoAllowWhenApproved"}` |
| 却下された | 403 | `reason` が `APPROVAL_DENIED` |
| 待ち時間内に決まらなかった | 403 | `reason` が `APPROVAL_PENDING` |
| `X-User-Id` が無い | 401 | `"message":"X-User-Id header is required"` |

却下されたときの例:

```json
{
  "code": 7,
  "message": "access request was not approved",
  "details": [{
    "@type": "type.googleapis.com/google.rpc.ErrorInfo",
    "reason": "APPROVAL_DENIED",
    "domain": "authzen-arap-demo",
    "metadata": {"detail": "denied"}
  }]
}
```

### 承認されたあと

承認は 5 分間有効です。その間に同じユーザーが同じ API を呼ぶと、申請なしですぐに返ります。

```bash
curl -H 'X-User-Id: alice' localhost:8080/v1/echo/allow_when_approved
# すぐに {"message":"hello alice from ..."} が返る
```

- 承認はユーザーごとです。alice の承認は carol には効きません。
- 5 分を過ぎると、もう一度申請からやり直しになります。

### 待ち時間切れのあと

`APPROVAL_PENDING` が返っても、申請は残っています。もう一度同じリクエストを送ると、新しく申請せずに同じ申請を待ち直します。そのあいだに承認すれば、そのリクエストが 200 を返します。

> [!NOTE]
> エラーにはタスク ID を入れていません（ARAP §11.11：タスクの場所をエンドユーザーに渡さない）。承認者は一覧で、申請者と API から申請を探します。

## 4. 承認者として操作する（gRPC）

承認者用の API は PDP の gRPC（`localhost:50061`）だけで公開しています。HTTP では呼べません。承認者は metadata の `x-user-id` で自己申告します。

| RPC | 内容 |
| --- | --- |
| `authzen.v1.ApproverService/ListApproveRequests` | 未承認（pending）の申請の一覧 |
| `authzen.v1.ApproverService/ApproveRequest` | 申請を承認する |
| `authzen.v1.ApproverService/DenyRequest` | 申請を却下する |

> [!NOTE]
> 承認者向けの API は ARAP の範囲外です。このデモ独自の形です。

### サービスを確かめる

PDP は server reflection を有効にしているので、proto ファイルを渡さずに呼べます。

```bash
grpcurl -plaintext localhost:50061 list
grpcurl -plaintext localhost:50061 describe authzen.v1.ApproverService
```

```
authzen.v1.ApproverService is a service:
service ApproverService {
  rpc ApproveRequest ( .authzen.v1.ApproveRequestRequest ) returns ( .authzen.v1.ApproveRequestResponse );
  rpc DenyRequest ( .authzen.v1.DenyRequestRequest ) returns ( .authzen.v1.DenyRequestResponse );
  rpc ListApproveRequests ( .authzen.v1.ListApproveRequestsRequest ) returns ( .authzen.v1.ListApproveRequestsResponse );
}
```

### 申請の一覧（ListApproveRequests）

```bash
grpcurl -plaintext -H 'x-user-id: bob' \
  localhost:50061 authzen.v1.ApproverService/ListApproveRequests
```

```json
{
  "requests": [
    {
      "taskId": "tsk_1misY9gTegr1tPM69pgWIg",
      "subject": { "type": "user", "id": "alice" },
      "resource": { "type": "grpc_method", "id": "/demo.echo.v1.EchoService/EchoAllowWhenApproved" },
      "action": { "name": "invoke" },
      "justification": "動作確認",
      "createdAt": "2026-12-15T14:16:50Z",
      "expiresAt": "2026-12-16T14:16:50Z"
    }
  ]
}
```

- 申請が無いときは `{}` が返ります。
- grpcurl は出力のフィールド名を camelCase（`taskId`）にします。入力では `task_id` も `taskId` も使えます。

jq があれば、先頭の申請の ID を変数に入れておくと楽です。

```bash
TASK_ID=$(grpcurl -plaintext -H 'x-user-id: bob' \
  localhost:50061 authzen.v1.ApproverService/ListApproveRequests | jq -r '.requests[0].taskId')
echo "$TASK_ID"
```

### 承認する（ApproveRequest）

```bash
grpcurl -plaintext -H 'x-user-id: bob' \
  -d "{\"task_id\": \"$TASK_ID\", \"comment\": \"ok\"}" \
  localhost:50061 authzen.v1.ApproverService/ApproveRequest
```

```json
{
  "decision": {
    "taskId": "tsk_1misY9gTegr1tPM69pgWIg",
    "status": "approved",
    "decidedBy": "bob",
    "decidedAt": "2026-12-15T14:16:53Z",
    "decidedFrom": "[::1]:56517",
    "comment": "ok"
  },
  "approval": {
    "id": "apr_x7Q6xbMoXJgehQuPubsWeA",
    "approvedAt": "2026-12-15T14:16:53Z",
    "approvedUntil": "2026-12-15T14:21:53Z"
  }
}
```

- `decision` は承認の記録です。誰が（`decidedBy`）、いつ（`decidedAt`）、どこから（`decidedFrom`、送信元のアドレス）承認したかが入ります。
- `approval.approvedUntil` は、承認時刻に `PDP_APPROVAL_TTL`（5 分）を足した時刻です。

### 却下する（DenyRequest）

```bash
grpcurl -plaintext -H 'x-user-id: bob' \
  -d "{\"task_id\": \"$TASK_ID\", \"comment\": \"not now\"}" \
  localhost:50061 authzen.v1.ApproverService/DenyRequest
```

```json
{
  "decision": {
    "taskId": "tsk_zro6UMQ7dRs7x5He3OI7lQ",
    "status": "denied",
    "decidedBy": "bob",
    "decidedAt": "2026-12-15T14:23:27Z",
    "decidedFrom": "[::1]:51193",
    "comment": "not now"
  }
}
```

### エラーになるとき

| 状況 | gRPC のコード | メッセージ |
| --- | --- | --- |
| `x-user-id` を付けていない | `Unauthenticated` | `x-user-id metadata is required` |
| 自分の申請を承認・却下しようとした | `PermissionDenied` | `requesters cannot approve or deny their own requests` |
| 承認・却下済み、取り消し済み、期限切れの申請 | `FailedPrecondition` | `the task is denied` など |
| 存在しない `task_id` | `NotFound` | `unknown task` |

自己承認の例（alice が自分の申請を承認しようとする）:

```bash
grpcurl -plaintext -H 'x-user-id: alice' \
  -d "{\"task_id\": \"$TASK_ID\"}" \
  localhost:50061 authzen.v1.ApproverService/ApproveRequest
```

```
ERROR:
  Code: PermissionDenied
  Message: requesters cannot approve or deny their own requests
```

このとき申請は pending のまま残り、PDP のログに「不適格な承認の試み」が記録されます。

```
WARN ineligible approval attempt: self-approval task_id=tsk_... approver=alice from=[::1]:56516
```

## 5. 通しで試す

端末 A と B で PDP と app を起動したあと、端末 C で次を順に実行します。

```bash
# 1. alice が承認の要る API を呼ぶ（バックグラウンドで待たせる）
curl -s -H 'X-User-Id: alice' -H 'X-Justification: 動作確認' \
  localhost:8080/v1/echo/allow_when_approved &

# 2. bob が申請を確認する
sleep 1
grpcurl -plaintext -H 'x-user-id: bob' \
  localhost:50061 authzen.v1.ApproverService/ListApproveRequests

# 3. bob が承認する
TASK_ID=$(grpcurl -plaintext -H 'x-user-id: bob' \
  localhost:50061 authzen.v1.ApproverService/ListApproveRequests | jq -r '.requests[0].taskId')
grpcurl -plaintext -H 'x-user-id: bob' -d "{\"task_id\": \"$TASK_ID\"}" \
  localhost:50061 authzen.v1.ApproverService/ApproveRequest

# 4. 数秒以内に 1 のリクエストが返る
wait
# {"message":"hello alice from /demo.echo.v1.EchoService/EchoAllowWhenApproved"}

# 5. 5 分以内なら、もう一度呼んでもすぐに返る
curl -s -H 'X-User-Id: alice' localhost:8080/v1/echo/allow_when_approved
```

承認してから 1 のリクエストが返るまでは、PEP の確認間隔のぶん（最大 10 秒）かかります。

### ほかに試せること

| 試すこと | 手順 | 結果 |
| --- | --- | --- |
| 却下 | 3 で `DenyRequest` を呼ぶ | 1 が HTTP 403（`APPROVAL_DENIED`） |
| 自己承認 | 3 で `x-user-id: alice` にする | `PermissionDenied`。申請は pending のまま |
| 時間切れ | app を `PEP_WAIT_TIMEOUT=10s` で起動し、承認しない | 1 が HTTP 403（`APPROVAL_PENDING`）。もう一度呼ぶと同じ申請を待ち直す |
| 承認の使い回し | 承認後に `X-User-Id: carol` で呼ぶ | carol 用の新しい申請が出る |
| 承認の期限切れ | PDP を `PDP_APPROVAL_TTL=1m` で起動し、承認から 1 分後に呼ぶ | 新しい申請が出る |

### PDP を直接叩く

PEP と PDP の間のやり取り（AuthZEN / ARAP の JSON）は、curl で直接見られます。

```bash
# メタデータ
curl -s localhost:8081/.well-known/authzen-configuration | jq .

# 評価（申請できる拒否が返る）
curl -s localhost:8081/access/v1/evaluation -d '{
  "subject":  {"type": "user", "id": "alice"},
  "resource": {"type": "grpc_method", "id": "/demo.echo.v1.EchoService/EchoAllowWhenApproved"},
  "action":   {"name": "invoke"}
}' | jq .

# タスクの状態
curl -s localhost:8081/access/v1/requests/$TASK_ID | jq .
```

エンドポイントの一覧は [設計](design/README.md#51-http-エンドポイントgateway-で公開) を見てください。

## 6. ログを見る

PDP と app は、届いたリクエストとレスポンスの中身を構造化ログ（Go の `log/slog`）で出します。1 回の呼び出しが 1 行になります。

| プロセス | `msg` | いつ出るか | 主な項目 |
| --- | --- | --- | --- |
| app | `http` | grpc-gateway が HTTP を受けたとき | `req_header`（`X-User-Id`、`X-Justification`）、`resp` |
| app | `grpc` | app の gRPC サーバーが呼ばれたとき（PEP に拒否されたときも出る） | `metadata`（`x-user-id`、`x-justification`）、`req`、`code`、`resp` |
| app | `pep: ...` | PEP が評価・申請・状態確認をしたとき | `subject`、`method`、`decision`、`reason`、`task_id`、`status` |
| pdp | `http` | AuthZEN / ARAP の HTTP API が呼ばれたとき | `req`、`resp`（実際に送受信した JSON）、`req_header`（`Idempotency-Key`）、`resp_header`（`Location`、`Retry-After`） |
| pdp | `grpc` | gRPC が呼ばれたとき（承認者 API など） | `metadata`（`x-user-id`）、`req`、`code`、`resp` |
| pdp | `access request decided` | 承認・却下したとき | `task_id`、`status`、`by`、`from` |

- エラーのとき（HTTP 400 以上、gRPC が `OK` 以外）は `level=WARN` で出ます。
- PDP の HTTP（評価や申請）は in-process 型の grpc-gateway で、gRPC の interceptor を通りません。そのため PDP の `http` の行に、PEP と PDP の間でやり取りした JSON がそのまま出ます。

### text 形式（既定）

入れ子の項目は、`req.subject.id=alice` のようにドットでつないだキーで出ます。PDP の評価の行は次のようになります（読みやすいよう折り返しています）。

```
time=2026-12-15T23:34:50.458+09:00 level=INFO msg=http method=POST path=/access/v1/evaluation status=200
  req.action.name=invoke req.resource.id=/demo.echo.v1.EchoService/EchoAllowWhenApproved
  req.resource.type=grpc_method req.subject.id=alice req.subject.type=user
  resp.context.access_request.endpoint=http://localhost:8081/access/v1/requests
  resp.context.access_request.expires_at=2026-12-15T14:49:50Z
  resp.context.evaluation_id=eval_69oZ63GxpACmYcU6c8Jjwg resp.context.reason=approval_required
  resp.decision=false ...
```

承認者 API の行:

```
time=... level=INFO msg=grpc method=/authzen.v1.ApproverService/ApproveRequest metadata.x-user-id=bob
  req.task_id=tsk_0kaB6qG4M8CIrpl-q4SPDw code=OK resp.approval.approved_until=2026-12-15T14:39:52Z
  resp.decision.decided_by=bob resp.decision.decided_from=[::1]:65043 resp.decision.status=approved ...
```

### json 形式

`LOG_FORMAT=json` で起動すると、1 行 1 JSON になります。リクエストとレスポンスは入れ子のオブジェクトのまま出るので、jq で絞り込めます。

```bash
LOG_FORMAT=json go run ./cmd/pdp 2>&1 | tee pdp.log
```

```json
{"time":"...","level":"INFO","msg":"http","method":"POST","path":"/access/v1/requests","status":202,
 "req_header":{"Idempotency-Key":"AJ7HLo5PQ6PcxFygbfci1A"},
 "req":{"subject":{"id":"alice","type":"user"},"resource":{...},"action":{"name":"invoke"},
        "context":{"justification":"log test"},
        "denial":{"evaluation_id":"eval_ZJ--rNuwdJ_lx_i9EVn2PA","expires_at":"2026-12-15T14:49:24Z",...},
        "client":{"id":"authzen-arap-demo-app"}},
 "resp_header":{"Location":"http://localhost:8081/access/v1/requests/tsk_ciEy3CflRgC9_WVNp4FebQ"},
 "resp":{"task":{"id":"tsk_ciEy3CflRgC9_WVNp4FebQ","status":"pending",...}}}
```

ログは標準エラー出力に出ます。ファイルにも残すときは、上のように `2>&1 | tee` を使います。

```bash
# 評価のリクエストとレスポンスだけを見る
jq 'select(.path == "/access/v1/evaluation") | {req, resp}' pdp.log

# 申請の本文だけを見る
jq 'select(.path == "/access/v1/requests" and .method == "POST") | .req' pdp.log
```

## 困ったとき

| 症状 | 確かめること |
| --- | --- |
| app へのリクエストが 503（`authorization service is unavailable`）になる | PDP が起動しているか。`PDP_URL` が合っているか |
| `bind: address already in use` で起動しない | 前に起動したプロセスが残っていないか。`*_ADDR` でポートを変える |
| 承認したのにリクエストが返らない | 確認間隔のぶん待つ（最大 10 秒）。それより長ければ、app のログで `pep: task status` が出ているか |
| 一覧に申請が出ない | app のログに `access request submitted` が出ているか。PDP を再起動すると申請は消える |
| grpcurl が `Failed to dial target host` になる | PDP の gRPC（`:50061`）に向けているか。app の `:50051` には承認者 API は無い |
| 一覧の `justification` が文字化けする・空になる | Windows の Git Bash などでは、コマンドラインの日本語が UTF-8 で送られないことがある。ヘッダーを UTF-8 のファイルに書いて `curl -H @headers.txt ...` で渡す |
