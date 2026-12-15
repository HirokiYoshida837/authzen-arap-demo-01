# デモ用アプリケーションの設計

![img.png](img.png)

AuthZEN Authorization API と ARAP（Access Request and Approval Profile）の流れを、gRPC + grpc-gateway で動かして見せるデモ。
本番利用は想定しない。

## 1. 構成

| プロセス | 中身 | 待ち受け（既定） |
| --- | --- | --- |
| app | デモ用アプリ（gRPC サーバー + PEP interceptor）と、grpc-gateway（proxy 型） | gRPC `:50051` / HTTP `:8080` |
| pdp | PDP（AuthZEN + ARAP）と承認者用 gRPC。grpc-gateway（in-process 型） | gRPC `:50061` / HTTP `:8081` |

- 1 つの Go module に `cmd/app` と `cmd/pdp` を置き、それぞれ `go run` で起動する
- proto からのコード生成は buf を使う
- データはすべてインメモリ（`sync.Mutex` + map 程度）。再起動で消える
- 通信は HTTP（TLS なし）、認証なし

### 1.1 デモ用アプリ（app）

- grpc-gateway（proxy 型）で、gRPC サーバーを HTTP として外部に公開する
- セッションのチェックはしない。呼び出し元は `X-User-Id` ヘッダーの自己申告（→ 3.1）
- 用意する API は 2 つ。どちらも `hello <user> from <method>` のような文字列を返すだけ

| HTTP | gRPC メソッド | 承認 |
| --- | --- | --- |
| `GET /v1/echo/always_allow` | `demo.echo.v1.EchoService/EchoAlwaysAllow` | 不要 |
| `GET /v1/echo/allow_when_approved` | `demo.echo.v1.EchoService/EchoAllowWhenApproved` | 必要（`require_approve`） |

- PEP は gRPC サーバー側の unary interceptor として実装する（→ 4）

### 1.2 PDP（pdp）

- AuthZEN Access Evaluation API と、ARAP の Access Request Service（申請・タスク）を 1 つのプロセスで持つ
  - ARAP では ARS を PDP が兼ねてよい。拒否と申請の結び付けは、同じストアを見る `evaluation_id` で行う（`binding_token` は使わない）
- grpc-gateway の in-process 型（`RegisterXxxHandlerServer`）で HTTP を公開する
- 承認が必要かどうかは、デモ用アプリの proto に付けたカスタムアノテーション `require_approve` で判断する（→ 2.2）
- 承認者用の API（一覧・承認・却下）は gRPC だけで公開する。HTTP（gateway）には載せない（→ 5.5）
- 本来は管理者ロールの人だけが承認できるべきだが、デモなので認証はしない。承認者は `x-user-id` metadata の自己申告で記録する

## 2. proto

```
proto/
├── demo/options/v1/options.proto   # カスタムアノテーションの定義
├── demo/echo/v1/echo.proto         # デモ用アプリ
├── authzen/v1/authzen.proto        # PDP: AuthZEN + ARAP（HTTP 公開）
└── authzen/v1/approver.proto       # PDP: 承認者用（gRPC のみ）
```

### 2.1 カスタムアノテーション

```proto
// demo/options/v1/options.proto
extend google.protobuf.MethodOptions {
  AuthzOptions authz = 50001;
}

message AuthzOptions {
  // true のメソッドは、承認者の承認がないと呼び出せない
  bool require_approve = 1;
}
```

```proto
// demo/echo/v1/echo.proto
service EchoService {
  rpc EchoAlwaysAllow(EchoRequest) returns (EchoResponse) {
    option (google.api.http) = { get: "/v1/echo/always_allow" };
  }
  rpc EchoAllowWhenApproved(EchoRequest) returns (EchoResponse) {
    option (google.api.http) = { get: "/v1/echo/allow_when_approved" };
    option (demo.options.v1.authz) = { require_approve: true };
  }
}
```

### 2.2 PDP がアノテーションを読む方法

- PDP はデモ用アプリの生成コード（`gen/go/demo/echo/v1`）を blank import し、`protoregistry.GlobalFiles` に登録させる
- PEP は評価リクエストの `resource.id` に gRPC のフルメソッド名（`/demo.echo.v1.EchoService/EchoAllowWhenApproved`）を入れる
- PDP はフルメソッド名から `MethodDescriptor` を引き、`proto.GetExtension(opts, optionsv1.E_Authz)` で `require_approve` を読む
- 登録されていないメソッドは拒否する（申請もできない）

## 3. AuthZEN へのマッピング

### 3.1 Subject

- HTTP の `X-User-Id` ヘッダーを、grpc-gateway の `WithIncomingHeaderMatcher` で gRPC metadata `x-user-id` に渡す
- PEP は metadata から取り出して Subject を組み立てる。無ければ `UNAUTHENTICATED`

### 3.2 評価リクエスト

```json
{
  "subject":  { "type": "user", "id": "alice" },
  "resource": { "type": "grpc_method", "id": "/demo.echo.v1.EchoService/EchoAllowWhenApproved" },
  "action":   { "name": "invoke" },
  "context":  {}
}
```

- 認可に関係する context は無し（空）。結び付けの比較も subject / resource / action だけで行う

## 4. PEP（app の interceptor）

### 4.1 処理の流れ

```mermaid
sequenceDiagram
    autonumber
    actor U as User（alice）
    participant GW as app / grpc-gateway
    participant PEP as app / PEP interceptor
    participant H as app / Echo ハンドラ
    participant PDP as pdp（HTTP）
    actor A as Approver（bob）

    U->>GW: GET /v1/echo/allow_when_approved<br/>X-User-Id: alice
    GW->>PEP: gRPC（metadata x-user-id）
    PEP->>PDP: POST /access/v1/evaluation
    PDP-->>PEP: decision: false<br/>context.reason, evaluation_id, access_request
    PEP->>PDP: POST /access/v1/requests（denial を添える）
    PDP-->>PEP: 202 task（pending, status_endpoint）

    loop 最大 60 秒。間隔は 2 秒から exponential backoff
        PEP->>PDP: GET status_endpoint
        PDP-->>PEP: task.status: pending
    end

    A->>PDP: gRPC ApproveRequest（task_id）

    PEP->>PDP: GET status_endpoint
    PDP-->>PEP: approved, result.approval
    PEP->>PDP: POST /access/v1/evaluation（context.approval 付き）
    PDP-->>PEP: decision: true
    PEP->>H: handler 実行
    H-->>U: hello alice from EchoAllowWhenApproved
```

1. `x-user-id` から Subject を作る
2. 手元に有効な承認（→ 4.3）があれば、`context.approval` に入れて評価する。無ければ空の context で評価する
3. `decision: true` → handler を実行する
4. `decision: false` で `context.access_request` が無い → `PERMISSION_DENIED`
5. `decision: false` で `context.access_request` がある（申請できる拒否）→ PEP が自動で申請を出す
   - 同じ (subject, method) の申請が手元で `pending` のまま残っていれば、新しく出さずにそれを待ち直す（→ 4.4）
   - `X-Justification` ヘッダーがあれば `context.justification` に入れる（任意）
6. タスクの状態を確認しながら待つ（→ 4.2）
   - `approved` → `result.approval` を手元に保存し、`context.approval` 付きで評価し直す。`decision: true` なら handler を実行する
   - `denied` / `cancelled` / `expired` / `failed` → すぐに `PERMISSION_DENIED`
   - 知らない `status` や、`reevaluate` 以外の `result.mode` は「承認されていない」として扱う（ARAP §11.5, §11.6）
   - 待ち時間切れ → `PERMISSION_DENIED`（`APPROVAL_PENDING`）
7. 評価し直しで拒否されたら、`next_action` に従う（ARAP §11.8）
   - `request`（`approval_expired` / `out_of_scope`）→ 手元の承認を捨てて 5 からやり直す。`context.access_request` が無ければ `none` として扱う
   - `none`（`approval_unverifiable` / `policy_denied`）→ 手元の承認を捨てて `PERMISSION_DENIED`
   - `next_action` が無ければ `reason` の既定値に従い、それも分からなければ `context.access_request` の有無で決める

申請先は PDP のメタデータの `access_request_endpoint` を使う。拒否レスポンスの `access_request.endpoint` が来た場合は、メタデータと同じ origin であることを確かめてから使う（ARAP §11.2）。

### 4.2 待ち方

| 項目 | 既定値 | 環境変数 |
| --- | --- | --- |
| 待ち時間の上限 | 60 秒 | `PEP_WAIT_TIMEOUT` |
| 最初の確認間隔 | 2 秒 | `PEP_POLL_INITIAL_INTERVAL` |
| 間隔の倍率 | 2 | `PEP_POLL_MULTIPLIER` |
| 間隔の上限 | 10 秒 | `PEP_POLL_MAX_INTERVAL` |

- 間隔は 2 → 4 → 8 → 10 → 10 … 秒。それぞれに ±20% のジッターを加える（ARAP §11.5 は「ジッター付きの exponential backoff、上限は 1 分以内」を SHOULD としている）
- PDP が `Retry-After` を返したら、計算した間隔と比べて長いほうを使う（Retry-After を守るのは MUST）
- `task.expires_at` を過ぎたら、待ち時間の上限より前でも待つのをやめる（MUST）
- 呼び出し元のリクエストがキャンセルされたら、待つのをやめる（タスクはそのまま残す）

### 4.3 承認の保持

- PEP はプロセス内に (subject, method) → `approval` を保持する
- `approval.approved_until` を過ぎたものは捨て、以降の評価に使わない
- 承認は 5 分間有効なので、その間は同じユーザーが同じ API を呼ぶと、申請なしで許可される
- ただし PEP が承認を持っているだけで許可はしない。呼び出しのたびに `context.approval` 付きで PDP に評価してもらう（ARAP §11.9.1：承認のキャッシュは MAY だが、それだけで以降の評価を許可してはならない）

### 4.4 待ち時間切れのとき

- gRPC の `PERMISSION_DENIED` に `google.rpc.ErrorInfo` を付けて返す。gateway 経由では HTTP 403 になる

```json
{
  "code": 7,
  "message": "approval is pending",
  "details": [{
    "@type": "type.googleapis.com/google.rpc.ErrorInfo",
    "reason": "APPROVAL_PENDING",
    "domain": "authzen-arap-demo"
  }]
}
```

- タスク ID や `status_endpoint` などの「タスクの場所」はユーザーに返さない（ARAP §11.11）。タスクは PEP の中だけで (subject, method) をキーに持つ
- タスクは取り消さずに残す。同じユーザーがもう一度同じ API を呼ぶと、PEP はそのタスクを待ち直す
- 承認者は `ListApproveRequests` で、申請者と API から申請を探す

## 5. PDP

### 5.1 HTTP エンドポイント（gateway で公開）

| メソッド | パス | 用途 |
| --- | --- | --- |
| GET | `/.well-known/authzen-configuration` | メタデータ |
| POST | `/access/v1/evaluation` | 評価（ARAP の拡張込み） |
| POST | `/access/v1/requests` | アクセス申請 |
| GET | `/access/v1/requests/{task_id}` | タスクの状態（`status_endpoint`） |
| POST / DELETE | `/access/v1/requests/{task_id}/cancel` | 申請の取り消し |

パスは ARAP Draft の例に合わせている。PEP は `status_endpoint` と `links.cancel` を中身の分からない URL として扱い、自分で組み立てない。

メタデータ:

```json
{
  "policy_decision_point": "http://localhost:8081",
  "access_evaluation_endpoint": "http://localhost:8081/access/v1/evaluation",
  "access_request_endpoint": "http://localhost:8081/access/v1/requests",
  "capabilities": ["urn:openid:authzen:capability:access-request"]
}
```

- `access_request_endpoint` の掲載は MUST、`capabilities` は SHOULD（ARAP §12.1）
- 署名付きのもの（`binding_token`、`approval.state`）は出さないので、`jwks_uri` は載せない

JSON の形は ARAP Draft の例に合わせる。grpc-gateway で合わせるための工夫:

- `runtime.JSONPb{ MarshalOptions: { UseProtoNames: true } }` で snake_case のフィールド名にする
- 自由な形の `context` は `google.protobuf.Struct` で持つ
- `decision` は `optional bool` にして、`false` も出力されるようにする
- `202 Accepted` や `Location` / `Retry-After` ヘッダーは、ハンドラで `grpc.SetHeader` した metadata を `WithForwardResponseOption` で HTTP に移す
- エラーは `WithErrorHandler` で `application/problem+json`（RFC 9457）に変換する。`type` は `urn:openid:authzen:access-request:error:<code>`

### 5.2 評価のポリシー

```
evaluate(subject, resource, action, context):
  method = registry.find(resource.id)
  if method is not found or action.name != "invoke":
    return deny()                                   # access_request なし
  if not method.require_approve:
    return permit()

  if context.approval exists:
    return verifyApproval(...)                      # 5.3

  ev = store.evaluations.save(subject, resource, action, expires_at = now + PDP_DENIAL_TTL)
  return deny(reason = "approval_required", evaluation_id = ev.id,
              access_request = { endpoint, expires_at })
```

初回の拒否レスポンス:

```json
{
  "decision": false,
  "context": {
    "reason": "approval_required",
    "evaluation_id": "eval_...",
    "evaluated_at": "2026-12-15T01:00:00Z",
    "access_request": {
      "endpoint": "http://localhost:8081/access/v1/requests",
      "expires_at": "2026-12-15T01:15:00Z"
    }
  }
}
```

### 5.3 `context.approval` の検証

| # | 検証 | 失敗時の reason / next_action |
| --- | --- | --- |
| 1 | `approval.id` がストアにある | `approval_unverifiable` / `none` |
| 2 | 承認がタスクに結び付き、タスクが `approved` | `approval_unverifiable` / `none` |
| 3 | `approved_until` が現在時刻より後 | `approval_expired` / `request`（新しい `access_request` 付き） |
| 4 | 承認の subject / resource / action が今回の評価と一致 | `out_of_scope` / `request`（新しい `access_request` 付き） |
| 5 | 1〜4 を満たせば許可 | — |

- `approval.id` を知っているだけでは許可しない（2〜4 の結び付けを必ず見る）
- 3 の期限は、リクエストに入っている `approved_until` ではなくストアの値で判定する（平文で届いた時刻は信用しない。ARAP §12.3.1）
- 承認があっても、現在のポリシーは毎回評価する（ARAP §12.3）。たとえば `require_approve` の外れたメソッドは承認なしで許可、登録されていないメソッドは拒否のまま

### 5.4 アクセス申請とタスク

申請（`POST /access/v1/requests`）:

```json
{
  "subject":  { "type": "user", "id": "alice" },
  "resource": { "type": "grpc_method", "id": "/demo.echo.v1.EchoService/EchoAllowWhenApproved" },
  "action":   { "name": "invoke" },
  "context":  { "justification": "..." },
  "denial": {
    "evaluation_id": "eval_...",
    "evaluated_at": "2026-12-15T01:00:00Z",
    "expires_at": "2026-12-15T01:15:00Z",
    "reason": "approval_required"
  },
  "client": { "id": "authzen-arap-demo-app" }
}
```

- ヘッダー `Idempotency-Key` を付ける

検証:

| 検証 | 失敗時 |
| --- | --- |
| `denial.evaluation_id` がストアにあり、申請できる拒否として記録されている | `not_requestable`（400） |
| 記録された subject / resource / action と一致する | `invalid_denial_binding`（400） |
| 拒否の `expires_at` を過ぎていない（ストア側の値で判定） | `expired_denial`（410） |
| 同じ `Idempotency-Key` で同じ内容なら既存のタスクを返す。内容が違えば | `duplicate_request`（409） |

レスポンス（`202 Accepted`、`Location: <status_endpoint>`）:

```json
{
  "task": {
    "id": "tsk_...",
    "status": "pending",
    "status_endpoint": "http://localhost:8081/access/v1/requests/tsk_...",
    "expires_at": "2026-12-16T01:00:00Z",
    "links": { "cancel": "http://localhost:8081/access/v1/requests/tsk_.../cancel" }
  }
}
```

タスクの状態（`GET /access/v1/requests/{task_id}`）:

- `pending` の間は `Retry-After: 2` を付ける
- 承認済み:

```json
{
  "task": { "id": "tsk_...", "status": "approved", "status_endpoint": "...", "expires_at": "..." },
  "result": {
    "mode": "reevaluate",
    "approval": {
      "id": "apr_...",
      "approved_at": "2026-12-15T01:00:30Z",
      "approved_until": "2026-12-15T01:05:30Z"
    }
  }
}
```

- 却下は `status: "denied"`、`result` なし
- 状態のレスポンスには、承認者が誰かやコメントは含めない（ARAP §13.3.3）
- 存在しない ID は `unknown_task`（404）、`task.expires_at` を過ぎて消したものは `task_expired`（410）

取り消し（`POST` または `DELETE` `links.cancel`）:

- ボディは任意で `{ "reason": "...", "comment": "..." }`
- 成功すると `200 OK` で、`status: "cancelled"` のタスクを返す
- すでに終わったタスクは `invalid_task_state`（409）
- PEP は今のところ取り消しを使わない（待ち時間切れでもタスクは残す）。ARAP の形を見せるために用意しておく

タスクの状態遷移:

```mermaid
stateDiagram-v2
    [*] --> pending: 申請を受け付け
    pending --> approved: ApproveRequest
    pending --> denied: DenyRequest
    pending --> cancelled: cancel
    pending --> expired: task.expires_at を経過
    approved --> [*]
    denied --> [*]
    cancelled --> [*]
    expired --> [*]
```

### 5.5 承認者用 gRPC（HTTP には載せない）

承認者向けの一覧・承認・却下の API は ARAP の範囲外（ARAP §1）。ARAP の外側にある承認ワークフローとして、このデモ独自の形で用意する。

```proto
service ApproverService {
  // 未承認（pending）の申請の一覧
  rpc ListApproveRequests(ListApproveRequestsRequest) returns (ListApproveRequestsResponse);
  // 申請を承認する
  rpc ApproveRequest(ApproveRequestRequest) returns (ApproveRequestResponse);
  // 申請を却下する
  rpc DenyRequest(DenyRequestRequest) returns (DenyRequestResponse);
}
```

- `ListApproveRequests` は task_id、申請者、resource、action、justification、申請日時を返す
- `ApproveRequest` / `DenyRequest` は task_id と任意のコメントを受け取る
- 承認者は metadata `x-user-id` の自己申告。無ければ `UNAUTHENTICATED`
- 申請者と承認者が同じなら `PERMISSION_DENIED`（自己承認の禁止）。タスクは `pending` のまま
- `pending` 以外のタスクには `FAILED_PRECONDITION`
- 承認・却下のとき、次を記録する
  - 日時
  - 承認者（`x-user-id`）
  - 送信元 IP（`peer.FromContext` のアドレス）
  - コメント
- 承認すると approval を作る。`approved_until` は承認時刻 + `PDP_APPROVAL_TTL`（5 分）
- 呼び出しは grpcurl などで行う（server reflection を有効にする）

### 5.6 ストア（インメモリ）

| コレクション | 主なフィールド |
| --- | --- |
| `evaluations` | id, subject, resource, action, requestable, evaluated_at, expires_at |
| `tasks` | id, status, subject, resource, action, context, denial, client, created_at, expires_at, idempotency_key, decision（承認者・日時・IP・コメント） |
| `approvals` | id, task_id, subject, resource, action, approved_at, approved_until |
| `idempotency` | key → body のハッシュ, task_id |

- ID（`evaluation_id`、`task.id`、`approval.id`）は推測できないランダム値にプレフィックスを付ける

### 5.7 設定

| 項目 | 既定値 | 環境変数 |
| --- | --- | --- |
| 承認の有効期間 | 5 分 | `PDP_APPROVAL_TTL` |
| 拒否から申請できる期限 | 15 分 | `PDP_DENIAL_TTL` |
| タスクの保持期限 | 24 時間 | `PDP_TASK_TTL` |
| `pending` 時の `Retry-After` | 2 秒 | `PDP_RETRY_AFTER` |

## 6. ARAP からの意図的な逸脱

ARAP Draft 1（2026-12-03）と照らし合わせたうえで、デモの簡略化のために外しているもの。記事でもその旨を書く。

| ARAP の要件 | このデモ | 理由 |
| --- | --- | --- |
| 各エンドポイントは HTTPS（MUST、§12.1 ほか） | HTTP | ローカルデモ |
| 申請・状態確認・取り消しの呼び出し元を認証する（MUST、§13.1）。OAuth 2.0 が RECOMMENDED | 認証しない | デモの簡略化 |
| タスクの操作ごとに認可する（§13.3.3） | 誰でも状態を見られ、取り消せる | 同上 |
| 承認者の適格性を確かめる。自己承認、委任、職務分掌、利益相反など（MUST、§13.4.1） | 自己承認の禁止だけ | 同上 |
| PEP は Subject の代わりに申請することを示す（§13.1、ACTOR） | `client.id` だけを送る | ACTOR プロファイルは対象外 |

## 7. ディレクトリ構成

```
authzen-arap-demo-01/
├── go.mod
├── buf.yaml
├── buf.gen.yaml
├── proto/                 # 2 章
├── gen/go/                # buf generate の出力
├── cmd/
│   ├── app/               # デモ用アプリ + proxy 型 gateway
│   └── pdp/               # PDP + in-process 型 gateway + 承認者用 gRPC
└── internal/
    ├── app/
    │   ├── config/        # 環境変数
    │   ├── echo/          # Echo ハンドラ
    │   └── pep/           # interceptor、PDP クライアント、待ち方、承認の保持
    └── pdp/
        ├── config/        # 環境変数
        ├── policy/        # 評価、アノテーションの読み取り、approval の検証
        ├── ars/           # 申請、タスク、取り消し、冪等性
        ├── approver/      # 承認者用 gRPC
        ├── problem/       # ARAP のエラーコード
        ├── httpx/         # gateway の設定（ステータスコード、problem+json）
        ├── server/        # 組み立て
        └── store/         # インメモリストア
```

## 8. デモの手順

```sh
# 0. それぞれ別の端末で起動する
go run ./cmd/pdp
go run ./cmd/app

# grpcurl が無ければ: go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest

# 1. 承認が要る API を呼ぶ（承認されるまで最大 60 秒待つ）
curl -H 'X-User-Id: alice' -H 'X-Justification: 動作確認' localhost:8080/v1/echo/allow_when_approved

# 2. 別の端末で、承認者が申請を確認して承認する
grpcurl -plaintext -H 'x-user-id: bob' localhost:50061 authzen.v1.ApproverService/ListApproveRequests
grpcurl -plaintext -H 'x-user-id: bob' -d '{"task_id":"tsk_..."}' localhost:50061 authzen.v1.ApproverService/ApproveRequest

# 3. 1 のリクエストが hello alice ... を返す。5 分以内なら、もう一度呼んでもすぐに許可される
```
