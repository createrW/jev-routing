package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 审计与账本的 actor 种类（KTD22）；只有 principal 的 actor_id 引用 principals。
const (
	ActorPrincipal = "principal"
	ActorRobot     = "robot"
	ActorSystem    = "system"
)

// 审计结果。
const (
	AuditOK     = "ok"
	AuditDenied = "denied"
	AuditFailed = "failed"
)

// AuditEntry 是一行审计。严禁包含 Key 明文或其哈希、prompt、Bifrost admin 凭证。
type AuditEntry struct {
	ActorKind    string
	ActorID      string
	Action       string
	ObjectType   string
	ObjectID     string
	Result       string
	BeforeState  string
	AfterState   string
	Reason       string
	JevRequestID string
	// Details 序列化为 JSON 后写入 details_json。
	Details any
}

// InsertAudit 在调用方的事务中写入一行审计，使审计与对应的状态变更同生共死。
func InsertAudit(ctx context.Context, tx *sql.Tx, at time.Time, e AuditEntry) error {
	if e.ActorKind == "" || e.ActorID == "" || e.Action == "" || e.ObjectType == "" || e.ObjectID == "" {
		return errors.New("store: audit entry requires actor, action and object")
	}
	if e.Result == "" {
		e.Result = AuditOK
	}
	var details any
	if e.Details != nil {
		b, err := json.Marshal(e.Details)
		if err != nil {
			return fmt.Errorf("store: marshal audit details: %w", err)
		}
		details = string(b)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_log
		(at, actor_kind, actor_id, action, object_type, object_id, result, before_state, after_state, reason, jev_request_id, details_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		Millis(at), e.ActorKind, e.ActorID, e.Action, e.ObjectType, e.ObjectID, e.Result,
		nullable(e.BeforeState), nullable(e.AfterState), nullable(e.Reason), nullable(e.JevRequestID), details)
	return err
}

// AuditRow 是读出的审计行。
type AuditRow struct {
	ID           int64
	At           time.Time
	ActorKind    string
	ActorID      string
	Action       string
	ObjectType   string
	ObjectID     string
	Result       string
	BeforeState  string
	AfterState   string
	Reason       string
	JevRequestID string
	DetailsJSON  string
}

// ListAudit 按时间倒序读取某个对象的审计（objectType 为空时不过滤）。
func ListAudit(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, objectType, objectID string, limit int) ([]AuditRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	query := `SELECT id, at, actor_kind, actor_id, action, object_type, object_id, result,
		coalesce(before_state, ''), coalesce(after_state, ''), coalesce(reason, ''), coalesce(jev_request_id, ''), coalesce(details_json, '')
		FROM audit_log`
	var args []any
	if objectType != "" {
		query += ` WHERE object_type = ? AND object_id = ?`
		args = append(args, objectType, objectID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var at int64
		if err := rows.Scan(&r.ID, &at, &r.ActorKind, &r.ActorID, &r.Action, &r.ObjectType, &r.ObjectID, &r.Result,
			&r.BeforeState, &r.AfterState, &r.Reason, &r.JevRequestID, &r.DetailsJSON); err != nil {
			return nil, err
		}
		r.At = FromMillis(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
