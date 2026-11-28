// Package ledger 实现并发安全、幂等、attempt 级的预留/结算账本（KTD5、KTD6）。
//
// 所有写操作都在 store 写池的 BEGIN IMMEDIATE 事务内完成，事务内不做网络调用；
// 状态迁移用条件 UPDATE；分录幂等键见 KTD6；价格一律使用 reservation 上的快照。
package ledger

import (
	"time"

	"jevrouting/internal/pricing"
	"jevrouting/internal/store"
)

// 预留状态（KTD6 状态机）。
const (
	StateHeld         = "held"
	StateSettled      = "settled"
	StateReleased     = "released"
	StateUsageUnknown = "usage_unknown"
	StateProvisional  = "provisional"
	StateReconciled   = "reconciled"
)

// attempt 的 usage_state。
const (
	UsagePending        = "pending"
	UsageReported       = "reported"
	UsageNoneDefinitive = "none_definitive"
	UsageAmbiguous      = "ambiguous"
)

// 预算策略。
const (
	PolicyDowngrade = "downgrade"
	PolicyReject    = "reject"
)

// 网关作为 actor 写入的分录使用的身份。
const (
	ActorGateway    = "gateway"
	ActorReconciler = "reconciler"
)

// Ledger 是账本服务。
type Ledger struct {
	st    *store.Store
	now   func() time.Time
	quota QuotaConfig
}

// New 创建 Ledger；now 是账本时钟（准入时判断 grant 过期、额度日期也用它），为 nil 时使用 store 的时钟。
// 每日额度使用 DefaultQuota，启动时用 WithQuota 换成配置的值。
func New(st *store.Store, now func() time.Time) *Ledger {
	if now == nil {
		now = st.Now
	}
	return &Ledger{st: st, now: func() time.Time { return now().UTC() }, quota: DefaultQuota()}
}

// ChainAttempt 是已批准链中的一个 attempt 及其准入时的价格快照。
type ChainAttempt struct {
	Model           string        `json:"model"`
	Price           pricing.Price `json:"price"`
	MaxOutputTokens int64         `json:"max_output_tokens"`
}

// Candidate 是一个候选主模型及其已批准链（主模型 + fallback）。
type Candidate struct {
	Model string         `json:"model"`
	Tier  string         `json:"tier"`
	Chain []ChainAttempt `json:"chain"`
	// ReserveMicros 是该链的预留额 W（pricing.ReserveMicros）。
	ReserveMicros int64 `json:"reserve_micros"`
}

// AdmitRequest 是一次准入。
type AdmitRequest struct {
	// ReservationID 即服务端 jev_request_id。
	ReservationID string
	GrantID       string
	// Candidates 已按 KTD7 排好序：期望档位内最便宜者优先，其次是严格更便宜的档位。
	Candidates          []Candidate
	DesiredTier         string
	PromptTokensEst     int64
	MaxOutputTokens     int64
	TailAllowanceTokens int64
}

// AccountBalance 是一个预算账户的余额。
type AccountBalance struct {
	ID            string `json:"id"`
	LimitMicros   *int64 `json:"limit_micros"`
	HeldMicros    int64  `json:"held_micros"`
	SettledMicros int64  `json:"settled_micros"`
	ExcessMicros  int64  `json:"excess_micros"`
}

// Remaining 返回 limit − settled − held（可能为负；不限额时为 int64 最大值）。
func (b AccountBalance) Remaining() int64 {
	if b.LimitMicros == nil {
		return 1<<63 - 1
	}
	return *b.LimitMicros - b.SettledMicros - b.HeldMicros
}

// Admission 是准入结果。
type Admission struct {
	ReservationID string
	Chosen        Candidate
	ChosenIndex   int
	// Downgraded 为 true 表示选中的候选不在期望档位（budget_downgrade）。
	Downgraded   bool
	DepartmentID string
	// TeamID 与 QuotaDay 是准入时的团队快照与额度日期（KTD2）。
	TeamID   string
	QuotaDay string
	Accounts []AccountBalance
}

// AttemptEvidence 是一个 attempt 的终态证据（KTD6 终态矩阵的输入）。
type AttemptEvidence struct {
	AttemptNo  int
	UsageState string
	Outcome    string
	StatusCode int
	ErrorCode  string
	// PromptTokens 与 CompletionTokens 只对 reported 有意义。
	PromptTokens     int64
	CompletionTokens int64
	UsageEstimated   bool
	// DeliveredOutputTokensEst 是已交付输出的估算（ambiguous 时供临时结算使用）。
	DeliveredOutputTokensEst *int64
	FirstContentAt           *time.Time
	CompletedAt              *time.Time
	// BifrostLogID 是该 attempt 在 Bifrost 日志中的行 id。
	BifrostLogID string
}

// MaxTokensPerAttempt 是单个 attempt 证据中 token 数的上限，超出视为非法证据（也防止成本运算溢出）。
const MaxTokensPerAttempt = 100_000_000

// FinalizeRequest 是一次统一结算。
type FinalizeRequest struct {
	ReservationID string
	Attempts      []AttemptEvidence
	// DefaultAmbiguousReason 是已登记却没有证据的 attempt 的对账原因，默认 missing_evidence；
	// 清扫器使用 crash_no_evidence，网关在证据非法时使用 invalid_evidence。
	DefaultAmbiguousReason string
	// SweepReason 只由清扫器设置：reservation 没有任何已登记的 attempt 而被释放时，打开一个复核项，
	// 宽限期后由对账器查询 Bifrost 日志确认确实没有调用发生（KTD6 启动清扫）。
	SweepReason string
}

// FinalizeResult 是结算结果。
type FinalizeResult struct {
	State         string
	SettledMicros int64
	OverrunMicros int64
	// AlreadyFinal 为 true 表示 reservation 之前已结算，本次没有任何副作用。
	AlreadyFinal        bool
	ReconciliationItems []string
}
