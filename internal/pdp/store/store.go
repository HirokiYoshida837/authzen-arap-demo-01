// Package store は PDP のインメモリストア。
//
// PDP（評価）と ARS（申請・タスク）と承認者 API が同じ状態を見る。
// 拒否と申請の結び付けは evaluation_id で行う（binding_token は使わない）。
package store

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	authzenv1 "github.com/HirokiYoshida837/authzen-arap-demo-01/gen/go/authzen/v1"
)

// タスクの状態（ARAP §7.2）
const (
	StatusPending   = "pending"
	StatusApproved  = "approved"
	StatusDenied    = "denied"
	StatusExpired   = "expired"
	StatusCancelled = "cancelled"
	StatusFailed    = "failed"
)

// Target は評価・申請・承認を結び付ける subject / resource / action の組。
// このデモでは認可に関係する context は無いので、これだけで結び付ける。
type Target struct {
	Subject  *authzenv1.Subject
	Resource *authzenv1.Resource
	Action   *authzenv1.Action
}

// Equal は subject / resource / action が構造的に一致するかを返す（ARAP §10.1）。
func (t Target) Equal(o Target) bool {
	return proto.Equal(t.Subject, o.Subject) &&
		proto.Equal(t.Resource, o.Resource) &&
		proto.Equal(t.Action, o.Action)
}

// Clone はストアに保存するための複製を返す。
func (t Target) Clone() Target {
	return Target{
		Subject:  proto.CloneOf(t.Subject),
		Resource: proto.CloneOf(t.Resource),
		Action:   proto.CloneOf(t.Action),
	}
}

// Evaluation は「申請できる拒否」を返した評価の記録。
type Evaluation struct {
	ID          string
	Target      Target
	Requestable bool
	EvaluatedAt time.Time
	// この時刻までに申請しないと expired_denial
	ExpiresAt time.Time
}

// Task はアクセス申請（ARAP のタスク）。
type Task struct {
	ID            string
	Status        string
	Target        Target
	Justification string
	Denial        *authzenv1.Denial
	Client        *authzenv1.Client
	CreatedAt     time.Time
	ExpiresAt     time.Time
	// 承認・却下・取り消しの記録
	Decision *Decision
	// 承認されたときの承認 ID
	ApprovalID string
}

// Decision は承認・却下・取り消しの記録。
type Decision struct {
	Status  string
	By      string
	At      time.Time
	From    string
	Comment string
	Reason  string
}

// Approval は承認の記録。評価し直しで context.approval.id から引く。
type Approval struct {
	ID            string
	TaskID        string
	Target        Target
	ApprovedAt    time.Time
	ApprovedUntil time.Time
}

// IdempotencyEntry は Idempotency-Key ごとの記録（ARAP §13.2.3）。
type IdempotencyEntry struct {
	BodyHash string
	TaskID   string
}

// Data はストアの中身。Store.Do の中でだけ触る。
type Data struct {
	Evaluations map[string]*Evaluation
	Tasks       map[string]*Task
	Approvals   map[string]*Approval
	Idempotency map[string]*IdempotencyEntry
}

// Store は 1 つのロックで全体を守る、単純なインメモリストア。
type Store struct {
	mu   sync.Mutex
	data Data
}

func New() *Store {
	return &Store{data: Data{
		Evaluations: map[string]*Evaluation{},
		Tasks:       map[string]*Task{},
		Approvals:   map[string]*Approval{},
		Idempotency: map[string]*IdempotencyEntry{},
	}}
}

// Do はロックを取って fn を実行する。fn の中の読み書きはまとめて原子的になる。
// fn の外にポインタを持ち出して書き換えてはいけない。
func (s *Store) Do(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(&s.data)
}

// NewID は推測できない ID（128 bit のランダム値）にプレフィックスを付けて返す。
func NewID(prefix string) string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return prefix + "_" + base64.RawURLEncoding.EncodeToString(b)
}
