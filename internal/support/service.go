package support

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"jevrouting/internal/jev"
	"jevrouting/internal/ratelimit"
	"jevrouting/internal/store"
)

// 限制（KTD12）。
const (
	// MaxQuestionChars 是保存的问题文字上限（去敏之后截断）。
	MaxQuestionChars = 500
	maxAnswerChars   = 3900
	maxNoteChars     = 2000
	maxExternalRef   = 200
)

// 类型化错误。
var (
	ErrEmptyQuestion = errors.New("support: the question is empty")
	ErrNotFound      = store.ErrNotFound
	// ErrHandedOff 表示转人工记录已经转交，不能再改。
	ErrHandedOff = errors.New("support: the escalation has already been handed off")
	ErrInvalid   = errors.New("support: invalid input")
)

// RateLimitedError 表示提问太频繁。
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("support: too many questions, retry after %s", e.RetryAfter)
}

// Service 保存会话、回答问题并管理转人工记录。
type Service struct {
	st      *store.Store
	ans     *Answerer
	limiter *ratelimit.Limiter
	now     func() time.Time
}

// NewService 创建问答服务；perMinute 是每人每分钟的提问上限（默认 20）。
func NewService(st *store.Store, ans *Answerer, perMinute int, now func() time.Time) *Service {
	if perMinute <= 0 {
		perMinute = 20
	}
	if now == nil {
		now = st.Now
	}
	return &Service{st: st, ans: ans, limiter: ratelimit.New(perMinute, time.Minute, now), now: now}
}

// CleanQuestion 去掉疑似密钥并截断到 MaxQuestionChars 个字符（R23：只保存员工在问答框里输入的文字，并先去敏）。
func CleanQuestion(q string) string {
	q, _ = jev.Redact(strings.TrimSpace(q))
	if utf8.RuneCountInString(q) > MaxQuestionChars {
		q = string([]rune(q)[:MaxQuestionChars])
	}
	return q
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// AskResult 是一次提问的结果。
type AskResult struct {
	ThreadID string `json:"thread_id"`
	Question string `json:"question"`
	Answer
}

// Ask 回答一个问题并把问题（去敏、截断后）与回答存进会话。threadID 为空时新建会话；不是本人的会话返回 ErrNotFound。
func (s *Service) Ask(ctx context.Context, p store.Principal, threadID, question string) (*AskResult, error) {
	if ok, wait := s.limiter.Allow(p.ID); !ok {
		return nil, &RateLimitedError{RetryAfter: wait}
	}
	clean := CleanQuestion(question)
	if clean == "" {
		return nil, ErrEmptyQuestion
	}
	ans, err := s.ans.Answer(ctx, p, clean)
	if err != nil {
		return nil, err
	}
	ans.Text = truncate(ans.Text, maxAnswerChars)
	err = s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		now := store.Millis(s.now())
		if threadID == "" {
			threadID = store.NewID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO support_threads (id, principal_id, status, created_at, updated_at) VALUES (?, ?, 'open', ?, ?)`,
				threadID, p.ID, now, now); err != nil {
				return err
			}
		} else {
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT principal_id FROM support_threads WHERE id = ?`, threadID).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != p.ID) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE support_threads SET updated_at = ? WHERE id = ?`, now, threadID); err != nil {
				return err
			}
		}
		answered := 0
		if ans.Answered {
			answered = 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO support_messages (thread_id, role, text, intent, answered, created_at) VALUES (?, 'user', ?, ?, NULL, ?)`,
			threadID, clean, string(ans.Intent), now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO support_messages (thread_id, role, text, intent, answered, created_at) VALUES (?, 'bot', ?, ?, ?, ?)`,
			threadID, ans.Text, string(ans.Intent), answered, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &AskResult{ThreadID: threadID, Question: clean, Answer: ans}, nil
}

// Message 是会话里的一条消息。
type Message struct {
	ID        int64     `json:"id"`
	Role      string    `json:"role"`
	Text      string    `json:"text"`
	Intent    string    `json:"intent,omitempty"`
	Answered  *bool     `json:"answered,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Thread 是一次会话。
type Thread struct {
	ID          string      `json:"id"`
	PrincipalID string      `json:"principal_id"`
	Status      string      `json:"status"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
	Messages    []Message   `json:"messages"`
	Escalation  *Escalation `json:"escalation,omitempty"`
}

// Escalation 是一条转人工记录。
type Escalation struct {
	ID          string `json:"id"`
	ThreadID    string `json:"thread_id"`
	PrincipalID string `json:"principal_id"`
	Status      string `json:"status"`
	// Note 是员工转人工时写的补充说明；HandoffNote 是 AI 管理员登记转交时的备注（两者分开保存）。
	Note        string     `json:"note,omitempty"`
	HandoffNote string     `json:"handoff_note,omitempty"`
	ExternalRef string     `json:"external_ref,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	HandedOffAt *time.Time `json:"handed_off_at,omitempty"`
	HandedOffBy string     `json:"handed_off_by,omitempty"`
}

const escalationCols = `id, thread_id, principal_id, status, coalesce(note, ''), coalesce(handoff_note, ''), coalesce(external_ref, ''), created_at,
	handed_off_at, coalesce(handed_off_by, '')`

func scanEscalation(row interface{ Scan(...any) error }) (*Escalation, error) {
	var e Escalation
	var created int64
	var handed sql.NullInt64
	if err := row.Scan(&e.ID, &e.ThreadID, &e.PrincipalID, &e.Status, &e.Note, &e.HandoffNote, &e.ExternalRef, &created, &handed, &e.HandedOffBy); err != nil {
		return nil, err
	}
	e.CreatedAt = store.FromMillis(created)
	if handed.Valid {
		t := store.FromMillis(handed.Int64)
		e.HandedOffAt = &t
	}
	return &e, nil
}

func (s *Service) loadThreads(ctx context.Context, where string, args []any, limit int) ([]Thread, error) {
	rows, err := s.st.R.QueryContext(ctx, `SELECT id, principal_id, status, created_at, updated_at FROM support_threads`+where+
		` ORDER BY updated_at DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	var out []Thread
	for rows.Next() {
		var t Thread
		var created, updated int64
		if err := rows.Scan(&t.ID, &t.PrincipalID, &t.Status, &created, &updated); err != nil {
			rows.Close()
			return nil, err
		}
		t.CreatedAt, t.UpdatedAt, t.Messages = store.FromMillis(created), store.FromMillis(updated), []Message{}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i := range out {
		mrows, err := s.st.R.QueryContext(ctx, `SELECT id, role, text, coalesce(intent, ''), answered, created_at FROM support_messages
			WHERE thread_id = ? ORDER BY id`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for mrows.Next() {
			var m Message
			var answered sql.NullInt64
			var created int64
			if err := mrows.Scan(&m.ID, &m.Role, &m.Text, &m.Intent, &answered, &created); err != nil {
				mrows.Close()
				return nil, err
			}
			if answered.Valid {
				b := answered.Int64 == 1
				m.Answered = &b
			}
			m.CreatedAt = store.FromMillis(created)
			out[i].Messages = append(out[i].Messages, m)
		}
		if err := mrows.Err(); err != nil {
			mrows.Close()
			return nil, err
		}
		mrows.Close()
		e, err := scanEscalation(s.st.R.QueryRowContext(ctx, `SELECT `+escalationCols+` FROM support_escalations WHERE thread_id = ?`, out[i].ID))
		switch {
		case err == nil:
			out[i].Escalation = e
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
	}
	return out, nil
}

// Threads 返回某人最近的会话（含消息），最多 limit 个。员工只能看到自己的会话。
func (s *Service) Threads(ctx context.Context, principalID string, limit int) ([]Thread, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	return s.loadThreads(ctx, ` WHERE principal_id = ?`, []any{principalID}, limit)
}

// Escalate 把会话转人工（R20）：只有会话的所有者可以；同一会话重复转人工返回已有的记录。
func (s *Service) Escalate(ctx context.Context, p store.Principal, threadID, note string) (*Escalation, error) {
	note = truncate(CleanQuestion(note), maxNoteChars)
	var id string
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT principal_id FROM support_threads WHERE id = ?`, threadID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != p.ID) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM support_escalations WHERE thread_id = ?`, threadID).Scan(&id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		id = store.NewID()
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO support_escalations (id, thread_id, principal_id, status, note, created_at)
			VALUES (?, ?, ?, 'pending', ?, ?)`, id, threadID, p.ID, nullStr(note), store.Millis(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE support_threads SET status = 'escalated', updated_at = ? WHERE id = ?`, store.Millis(now), threadID); err != nil {
			return err
		}
		return store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: p.ID, Action: "support.escalate",
			ObjectType: "support_escalation", ObjectID: id, AfterState: "pending", Details: map[string]any{"thread_id": threadID}})
	})
	if err != nil {
		return nil, err
	}
	return scanEscalation(s.st.R.QueryRowContext(ctx, `SELECT `+escalationCols+` FROM support_escalations WHERE id = ?`, id))
}

// Handoff 由 AI 管理员把转人工记录标记为已转交（填写外部工单系统的编号）；本系统不调用外部系统。
func (s *Service) Handoff(ctx context.Context, actor store.Principal, escalationID, externalRef, note string) (*Escalation, error) {
	externalRef = strings.TrimSpace(externalRef)
	if utf8.RuneCountInString(externalRef) > maxExternalRef {
		return nil, fmt.Errorf("%w: external_ref is at most %d characters", ErrInvalid, maxExternalRef)
	}
	note = truncate(strings.TrimSpace(note), maxNoteChars)
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `SELECT status FROM support_escalations WHERE id = ?`, escalationID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return ErrHandedOff
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE support_escalations SET status = 'handed_off', handed_off_at = ?, handed_off_by = ?,
			external_ref = ?, handoff_note = ? WHERE id = ? AND status = 'pending'`,
			store.Millis(now), actor.ID, nullStr(externalRef), nullStr(note), escalationID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrHandedOff
		}
		return store.InsertAudit(ctx, tx, now, store.AuditEntry{ActorKind: store.ActorPrincipal, ActorID: actor.ID, Action: "support.handoff",
			ObjectType: "support_escalation", ObjectID: escalationID, BeforeState: "pending", AfterState: "handed_off",
			Reason: note, Details: map[string]any{"external_ref": externalRef}})
	})
	if err != nil {
		return nil, err
	}
	return scanEscalation(s.st.R.QueryRowContext(ctx, `SELECT `+escalationCols+` FROM support_escalations WHERE id = ?`, escalationID))
}

// AdminView 是 AI 管理员的问答运营看板。
type AdminView struct {
	Days        int            `json:"days"`
	Questions   int            `json:"questions"`
	Answered    int            `json:"answered"`
	ByIntent    map[string]int `json:"by_intent"`
	Escalations []*Escalation  `json:"escalations"`
	Pending     int            `json:"pending_escalations"`
	Threads     []Thread       `json:"recent_threads"`
}

// Admin 返回近 N 天的问答统计、转人工队列（待转交的在前）与最近的会话。
func (s *Service) Admin(ctx context.Context, days int) (*AdminView, error) {
	if days <= 0 || days > 31 {
		days = 7
	}
	since := store.Millis(s.now().Add(-time.Duration(days) * 24 * time.Hour))
	v := &AdminView{Days: days, ByIntent: map[string]int{}, Escalations: []*Escalation{}}
	rows, err := s.st.R.QueryContext(ctx, `SELECT coalesce(intent, ''), count(*), coalesce(sum(answered), 0) FROM support_messages
		WHERE role = 'bot' AND created_at >= ? GROUP BY 1`, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var intent string
		var n, answered int
		if err := rows.Scan(&intent, &n, &answered); err != nil {
			rows.Close()
			return nil, err
		}
		v.ByIntent[intent] = n
		v.Questions += n
		v.Answered += answered
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	erows, err := s.st.R.QueryContext(ctx, `SELECT `+escalationCols+` FROM support_escalations
		ORDER BY CASE status WHEN 'pending' THEN 0 ELSE 1 END, created_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	for erows.Next() {
		e, err := scanEscalation(erows)
		if err != nil {
			erows.Close()
			return nil, err
		}
		if e.Status == "pending" {
			v.Pending++
		}
		v.Escalations = append(v.Escalations, e)
	}
	if err := erows.Err(); err != nil {
		erows.Close()
		return nil, err
	}
	erows.Close()
	if v.Threads, err = s.loadThreads(ctx, ` WHERE updated_at >= ?`, []any{since}, 20); err != nil {
		return nil, err
	}
	if v.Threads == nil {
		v.Threads = []Thread{}
	}
	return v, nil
}

// Purge 删除早于保留天数的问答消息，以及消息已全部删除、也没有转人工记录的会话（KTD12 的保留策略）。
func (s *Service) Purge(ctx context.Context, retentionDays int) (int, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	cutoff := store.Millis(s.now().Add(-time.Duration(retentionDays) * 24 * time.Hour))
	deleted := 0
	err := s.st.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM support_messages WHERE created_at < ?`, cutoff)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted = int(n)
		_, err = tx.ExecContext(ctx, `DELETE FROM support_threads WHERE updated_at < ?
			AND NOT EXISTS (SELECT 1 FROM support_messages m WHERE m.thread_id = support_threads.id)
			AND NOT EXISTS (SELECT 1 FROM support_escalations e WHERE e.thread_id = support_threads.id)`, cutoff)
		return err
	})
	return deleted, err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
