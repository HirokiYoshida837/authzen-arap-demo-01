# authzen-arap-demo-01

[AuthZEN](https://openid.net/wg/authzen/) Authorization API と
[ARAP（Access Request and Approval Profile）Draft 1](https://openid.github.io/authzen/authzen-access-request-approval-profile-1_0.html)
の「拒否 → 申請 → 承認待ち → 評価し直し」という流れを、gRPC + grpc-gateway で動かして見せるデモです。

承認が必要な API を呼ぶと、PEP が自動で申請を出し、承認者が承認するまで待ってから処理を続けます。

> [!NOTE]
> 本番での利用は想定していません。認証なし・HTTP・インメモリで動きます（→ [ARAP からの意図的な逸脱](#arap-からの意図的な逸脱)）。

![構成図](docs/design/img.png)

## 構成

| プロセス | 中身 | 待ち受け（既定） |
| --- | --- | --- |
| app | デモ用アプリ（gRPC サーバー + PEP interceptor）と、grpc-gateway（proxy 型） | gRPC `:50051` / HTTP `:8080` |
| pdp | PDP（AuthZEN + ARAP）と承認者用 gRPC。grpc-gateway（in-process 型） | gRPC `:50061` / HTTP `:8081` |

- **app**: API を 2 つ公開します。どちらも `hello <user> from <method>` を返すだけです。呼び出し元は `X-User-Id` ヘッダーで自己申告します。

  | HTTP | gRPC メソッド | 承認 |
  | --- | --- | --- |
  | `GET /v1/echo/always_allow` | `demo.echo.v1.EchoService/EchoAlwaysAllow` | 不要 |
  | `GET /v1/echo/allow_when_approved` | `demo.echo.v1.EchoService/EchoAllowWhenApproved` | 必要 |

- **PEP**: app の gRPC サーバーに unary interceptor として入っています。ハンドラを呼ぶ前に PDP に評価してもらいます。
- **PDP**: 承認が必要かどうかを、app の proto に付けたカスタムアノテーションで判断します。

  ```proto
  rpc EchoAllowWhenApproved(EchoAllowWhenApprovedRequest) returns (EchoAllowWhenApprovedResponse) {
    option (google.api.http) = {get: "/v1/echo/allow_when_approved"};
    option (demo.options.v1.authz) = {require_approve: true};
  }
  ```

  PDP は app の生成コードを import し、`protoregistry` からフルメソッド名でこのアノテーションを読みます。

- **承認者用 API**: 一覧・承認・却下を gRPC だけで公開します。ARAP の範囲外なので、このデモ独自の形です。

## 流れ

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

- 承認は 5 分間有効です。その間は、同じユーザーが同じ API を呼ぶと申請なしで許可されます。ただし PEP は毎回、承認を付けて PDP に評価してもらいます。
- 60 秒待っても承認されなければ、HTTP 403（`APPROVAL_PENDING`）を返します。申請は残るので、もう一度呼ぶと同じ申請を待ち直します。
- 却下されると HTTP 403（`APPROVAL_DENIED`）を返します。
- 自分の申請を自分で承認することはできません。

## 動かし方

Go 1.27 以降が必要です（`go.mod` の `go` ディレクティブ）。ここでは最短の手順だけを書きます。設定・エラー・試せるシナリオなどの詳しい手順は [docs/usage.md](docs/usage.md) を見てください。

```sh
# それぞれ別の端末で起動する
go run ./cmd/pdp
go run ./cmd/app
```

### 1. 承認が要らない API

```sh
curl -H 'X-User-Id: alice' localhost:8080/v1/echo/always_allow
# {"message":"hello alice from /demo.echo.v1.EchoService/EchoAlwaysAllow"}
```

### 2. 承認が要る API

承認されるまで最大 60 秒待ちます。`X-Justification` は任意で、申請の理由として承認者に見えます。

```sh
curl -H 'X-User-Id: alice' -H 'X-Justification: 動作確認' localhost:8080/v1/echo/allow_when_approved
```

### 3. 承認者が承認する（別の端末で）

grpcurl を使います（無ければ `go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest`）。

```sh
# 未承認の申請の一覧
grpcurl -plaintext -H 'x-user-id: bob' localhost:50061 authzen.v1.ApproverService/ListApproveRequests

# 承認する（DenyRequest なら却下）
grpcurl -plaintext -H 'x-user-id: bob' -d '{"task_id":"tsk_...","comment":"ok"}' \
  localhost:50061 authzen.v1.ApproverService/ApproveRequest
```

承認すると、2 で待っていたリクエストが `{"message":"hello alice from /demo.echo.v1.EchoService/EchoAllowWhenApproved"}` を返します。

### PDP を直接叩く

PEP と PDP の間のやり取り（AuthZEN / ARAP の JSON）は、curl で直接試せます。

```sh
curl -s localhost:8081/.well-known/authzen-configuration

curl -s localhost:8081/access/v1/evaluation -d '{
  "subject":  {"type": "user", "id": "alice"},
  "resource": {"type": "grpc_method", "id": "/demo.echo.v1.EchoService/EchoAllowWhenApproved"},
  "action":   {"name": "invoke"}
}'
```

```json
{
  "decision": false,
  "context": {
    "reason": "approval_required",
    "evaluation_id": "eval_...",
    "evaluated_at": "2026-12-15T01:00:00Z",
    "access_request": {
      "expires_at": "2026-12-15T01:15:00Z",
      "endpoint": "http://localhost:8081/access/v1/requests",
      "display": { "title": "承認が必要です", "...": "..." }
    }
  }
}
```

## PDP の HTTP エンドポイント

| メソッド | パス | 用途 |
| --- | --- | --- |
| GET | `/.well-known/authzen-configuration` | メタデータ |
| POST | `/access/v1/evaluation` | 評価（ARAP の拡張込み） |
| POST | `/access/v1/requests` | アクセス申請（`Idempotency-Key` 対応、202 Accepted） |
| GET | `/access/v1/requests/{task_id}` | タスクの状態（`status_endpoint`） |
| POST / DELETE | `/access/v1/requests/{task_id}/cancel` | 申請の取り消し |

エラーは `application/problem+json`（RFC 9457）で、`type` は `urn:openid:authzen:access-request:error:<code>` です。

## 設定（環境変数）

| 変数 | 既定値 | 内容 |
| --- | --- | --- |
| `PEP_WAIT_TIMEOUT` | `60s` | PEP が承認を待つ時間の上限 |
| `PEP_POLL_INITIAL_INTERVAL` | `2s` | タスクの状態を確認する最初の間隔 |
| `PEP_POLL_MULTIPLIER` | `2` | 確認間隔の倍率（±20% のジッター付き） |
| `PEP_POLL_MAX_INTERVAL` | `10s` | 確認間隔の上限 |
| `APP_GRPC_ADDR` / `APP_HTTP_ADDR` | `:50051` / `:8080` | app の待ち受け |
| `PDP_URL` | `http://localhost:8081` | app から見た PDP の URL |
| `PDP_APPROVAL_TTL` | `5m` | 承認の有効期間 |
| `PDP_DENIAL_TTL` | `15m` | 拒否から申請できる期限 |
| `PDP_TASK_TTL` | `24h` | タスクの保持期限 |
| `PDP_RETRY_AFTER` | `2s` | pending のタスクに付ける `Retry-After` |
| `PDP_GRPC_ADDR` / `PDP_HTTP_ADDR` | `:50061` / `:8081` | PDP の待ち受け |
| `PDP_PUBLIC_URL` | `http://localhost:8081` | レスポンスに入れる URL の基点 |
| `LOG_FORMAT` | `text` | ログの形式（`text` / `json`）。リクエスト・レスポンスの中身を構造化ログで出す |

## ARAP からの意図的な逸脱

デモを簡単にするため、次の要件は満たしていません。

| ARAP の要件 | このデモ |
| --- | --- |
| 各エンドポイントは HTTPS（MUST、§12.1 ほか） | HTTP |
| 申請・状態確認・取り消しの呼び出し元を認証する（MUST、§13.1） | 認証しない |
| タスクの操作ごとに認可する（§13.3.3） | 誰でも状態を見られ、取り消せる |
| 承認者の適格性を確かめる（MUST、§13.4.1） | 自己承認の禁止だけ |
| PEP は Subject の代わりに申請することを示す（§13.1、ACTOR） | `client.id` だけを送る |

## 開発

```sh
# テスト（PDP は HTTP 経由、PEP は本物の PDP につないで流れを確かめる）
go test ./...

# proto を変えたらコードを生成し直す（buf は go.mod の tool として固定している）
go tool buf lint
go tool buf generate
```

生成したコード（`gen/`）もコミットしています。

```
├── proto/        # proto 定義（アノテーション、Echo、AuthZEN / ARAP、承認者用）
├── gen/go/       # buf generate の出力
├── cmd/
│   ├── app/      # デモ用アプリ + proxy 型 gateway
│   └── pdp/      # PDP + in-process 型 gateway + 承認者用 gRPC
├── internal/
│   ├── app/      # echo、pep（interceptor・PDP クライアント・待ち方）
│   └── pdp/      # policy（評価）、ars（申請・タスク）、approver、store など
└── docs/design/  # 設計
```

- 使い方: [docs/usage.md](docs/usage.md)
- 設計: [docs/design/README.md](docs/design/README.md)
