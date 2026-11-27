package ledger

import (
	"errors"
	"fmt"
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
)

// BudgetInsufficientError 表示没有任何候选放得进预算；字段供 402 响应体使用（KTD7）。
type BudgetInsufficientError struct {
	// AccountID 是最先放不下的账户。
	AccountID       string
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
