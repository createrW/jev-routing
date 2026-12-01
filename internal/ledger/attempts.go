package ledger

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"jevrouting/internal/store"
)

// ErrAttemptNotRegistered 表示结算证据引用了从未登记的 attempt。
var ErrAttemptNotRegistered = errors.New("ledger: attempt was never registered")

// AttemptStart 是 Attempt Guard 在放行前登记的 attempt。
type AttemptStart struct {
	ReservationID string
	AttemptNo     int
	Model         string
	ConnectionID  string
}

// RegisterAttempt 在真正发出请求之前持久化 attempt 行（含 dispatched_at，KTD3）：
// reservation 必须仍处于 held，attempt n 的模型必须是已批准链的第 n 个模型；同一 attempt 重复登记相同模型时幂等。
func (l *Ledger) RegisterAttempt(ctx context.Context, a AttemptStart) error {
	return l.st.WriteTx(ctx, func(tx *sql.Tx) error {
		r, err := loadReservation(ctx, tx, a.ReservationID)
		if err != nil {
			return err
		}
		if r.State != StateHeld {
			return ErrReservationFinal
		}
		// attempt n 对应已批准链的第 n 个模型（Bifrost 的 fallback 序号与链位置一致）。
		if a.AttemptNo < 0 || a.AttemptNo >= len(r.Route.Chain) || r.Route.Chain[a.AttemptNo].Model != a.Model {
			return ErrModelNotApproved
		}
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT model FROM attempts WHERE reservation_id = ? AND attempt_no = ?`, a.ReservationID, a.AttemptNo).Scan(&existing)
		switch {
		case err == nil && existing == a.Model:
			return nil
		case err == nil:
			return ErrAttemptConflict
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO attempts (reservation_id, attempt_no, model, connection_id, dispatched_at, usage_state) VALUES (?, ?, ?, ?, ?, 'pending')`,
			a.ReservationID, a.AttemptNo, a.Model, nullStr(a.ConnectionID), store.Millis(l.now()))
		return err
	})
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return store.Millis(*t)
}

func nullTimeOr(t *time.Time, fallback int64) any {
	if t == nil {
		return fallback
	}
	return store.Millis(*t)
}
