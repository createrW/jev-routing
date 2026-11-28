package ledger

import (
	"errors"
	"fmt"
	"time"
)

// 账本操作的类型化错误；网关据此映射 HTTP 状态与原因码（KTD5、KTD7）。
var (
	ErrKeyRevoked          = errors.New("ledger: grant revoked")
	ErrKeyExpired          = errors.New("ledger: grant expired")
	ErrGrantNotActive      = errors.New("ledger: grant is not active")
	ErrGrantNotFound       = errors.New("ledger: grant not found")
	ErrReservationNotFound = errors.New("ledger: reservation not found")
	ErrReservationExists   = errors.New("ledger: reservation already exists")
	ErrReservationFinal    = errors.New("ledger: reservation is already finalized")
	ErrModelNotApproved    = errors.New("ledger: attempt model is not in the approved chain")
	ErrAttemptConflict     = errors.New("ledger: attempt already registered with a different model")
	ErrNoCandidates        = errors.New("ledger: no candidates")
	// ErrInvalidEvidence 表示结算证据非法（重复、负数、未知状态、超出上限）；没有任何写入。
	// 调用方应改用不带证据的 Finalize（DefaultAmbiguousReason="invalid_evidence"）把已登记的 attempt 冻结为未知。
	ErrInvalidEvidence = errors.New("ledger: invalid attempt evidence")
	// ErrInvalidRequest 表示准入请求自相矛盾（空链、链首与候选不符、预留额低于链的最坏成本）。
	ErrInvalidRequest = errors.New("ledger: invalid admission request")
	// ErrNoDepartment 表示授权所属人员不属于任何部门：没有每日额度可以约束它，拒绝准入（只可能来自 v0.2 遗留数据）。
	ErrNoDepartment = errors.New("ledger: the key owner does not belong to a department and has no daily quota")
	// ErrPrincipalInactive 表示授权所属人员已从组织中移除或被停用 AI 使用权；Key 的撤销可能还在路上，账本先拒绝。
	ErrPrincipalInactive = errors.New("ledger: the key owner is inactive or suspended")
)

// BudgetInsufficientError 表示没有任何候选放得进预算；字段供 402 响应体使用（KTD7）。
type BudgetInsufficientError struct {
	// AccountID 是最先放不下的账户；Kind 是它的种类（grant、department、quota）。
	AccountID string
	Kind      string
	// QuotaDay 与 ResetAt 只在 Kind=quota 时有意义：额度日期与下一次刷新的时刻。
	QuotaDay        string
	ResetAt         time.Time
	LimitMicros     int64
	SettledMicros   int64
	HeldMicros      int64
	RemainingMicros int64
	// RequiredMicros 是被考虑的候选中最小的预留额 W。
	RequiredMicros int64
}

func (e *BudgetInsufficientError) Error() string {
	return fmt.Sprintf("ledger: budget insufficient on %s (remaining %d, held %d, required %d micro-USD)",
		e.AccountID, e.RemainingMicros, e.HeldMicros, e.RequiredMicros)
}

// IsBudgetInsufficient 报告 err 是否为预算不足。
func IsBudgetInsufficient(err error) (*BudgetInsufficientError, bool) {
	var be *BudgetInsufficientError
	ok := errors.As(err, &be)
	return be, ok
}
