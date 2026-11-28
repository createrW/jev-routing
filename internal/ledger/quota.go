package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"jevrouting/internal/store"
)

// 每日额度（计划 003 的 KTD1、KTD2、KTD4、KTD9）。
//
// 每个 AI 用户每天一个预算账户 quota:<人员>:<YYYY-MM-DD>（owner_kind='quota'），在准入事务里按需创建，
// 上限 = 基础额度 + 覆盖当天的有效提额合计。准入把它与授权账户、部门账户一起放进路径账户（accounts_json），
// 因此冻结、结算、临时结算、人工调整与零漂移校验都沿用现有机制，费用计入准入当天的账户。
// 日期按企业时区划分；到期的提额不计入之后新建的账户，所以“自动恢复”不需要定时任务。

// QuotaConfig 是每日额度的配置。
type QuotaConfig struct {
	DailyBaseMicros      int64
	MaxExtraPerDayMicros int64
	Location             *time.Location
}

// DefaultQuota 是未配置时使用的额度：每天 $25，单日增加额合计上限 $200，UTC。
func DefaultQuota() QuotaConfig {
	return QuotaConfig{DailyBaseMicros: 25_000_000, MaxExtraPerDayMicros: 200_000_000, Location: time.UTC}
}

// WithQuota 返回使用给定额度配置的账本（启动时调用一次）。
func (l *Ledger) WithQuota(q QuotaConfig) *Ledger {
	if q.Location == nil {
		q.Location = time.UTC
	}
	out := *l
	out.quota = q
	return &out
}

// Quota 返回账本使用的额度配置。
func (l *Ledger) Quota() QuotaConfig { return l.quota }

// 预算账户的种类。
const (
	AccountGrant      = "grant"
	AccountDepartment = "department"
	AccountQuota      = "quota"
)

// QuotaAccountID 返回某人某天的额度账户 id。
func QuotaAccountID(principalID, day string) string { return "quota:" + principalID + ":" + day }

// QuotaDay 返回时刻 t 在企业时区的日期（YYYY-MM-DD）。
func (l *Ledger) QuotaDay(t time.Time) string { return t.In(l.quota.Location).Format(time.DateOnly) }

// Today 返回账本时钟下企业时区的今天。
func (l *Ledger) Today() string { return l.QuotaDay(l.now()) }

// ResetAt 返回某一天结束（下一天 0 点，企业时区）的时刻。
func (l *Ledger) ResetAt(day string) (time.Time, error) {
	d, err := time.ParseInLocation(time.DateOnly, day, l.quota.Location)
	if err != nil {
		return time.Time{}, fmt.Errorf("ledger: invalid quota day %q", day)
	}
	return time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, l.quota.Location), nil
}

// AddDays 返回 day 之后 n 天的日期（n 可为负）。
func (l *Ledger) AddDays(day string, n int) (string, error) {
	d, err := time.ParseInLocation(time.DateOnly, day, l.quota.Location)
	if err != nil {
		return "", fmt.Errorf("ledger: invalid quota day %q", day)
	}
	return time.Date(d.Year(), d.Month(), d.Day()+n, 0, 0, 0, 0, l.quota.Location).Format(time.DateOnly), nil
}

// queryer 是 *sql.Tx 与 *sql.DB 共有的查询方法。
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// quotaLimit 返回某人某天应有的额度上限：基础额度 + 覆盖当天的提额合计。
func (l *Ledger) quotaLimit(ctx context.Context, q queryer, principalID, day string) (int64, error) {
	var extra int64
	if err := q.QueryRowContext(ctx, `SELECT coalesce(sum(extra_micros_per_day), 0) FROM quota_overrides
		WHERE principal_id = ? AND start_day <= ? AND end_day >= ?`, principalID, day, day).Scan(&extra); err != nil {
		return 0, err
	}
	return l.quota.DailyBaseMicros + extra, nil
}

// principalRow 是准入需要的人员信息。
type principalRow struct {
	DepartmentID string
	TeamID       string
	Active       bool
	Suspended    bool
}

func loadPrincipal(ctx context.Context, q queryer, id string) (principalRow, error) {
	var p principalRow
	var dept, team sql.NullString
	var active, suspended int
	err := q.QueryRowContext(ctx, `SELECT department_id, team_id, active, ai_suspended FROM principals WHERE id = ?`, id).
		Scan(&dept, &team, &active, &suspended)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrPrincipalInactive
	}
	if err != nil {
		return p, err
	}
	p.DepartmentID, p.TeamID, p.Active, p.Suspended = dept.String, team.String, active == 1, suspended == 1
	return p, nil
}

// ensureQuotaAccount 在调用方的写事务里确保某人某天的额度账户存在（不存在则按应有上限创建），返回它的余额。
// 团队与部门是创建时的快照：当天换团队的人，当天的用量仍记在早上所在的团队。
func (l *Ledger) ensureQuotaAccount(ctx context.Context, tx *sql.Tx, principalID string, p principalRow, day string, nowMs int64) (AccountBalance, error) {
	id := QuotaAccountID(principalID, day)
	b, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, id))
	if err == nil {
		return b, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return b, err
	}
	limit, err := l.quotaLimit(ctx, tx, principalID, day)
	if err != nil {
		return b, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO budget_accounts (id, owner_kind, owner_id, principal_id, quota_day, team_id, department_id,
		limit_micros, created_at, updated_at) VALUES (?, 'quota', ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, principalID+":"+day, principalID, day, nullStr(p.TeamID), nullStr(p.DepartmentID), limit, nowMs, nowMs); err != nil {
		return b, fmt.Errorf("create quota account %s: %w", id, err)
	}
	return AccountBalance{ID: id, LimitMicros: &limit}, nil
}

// AccountKind 从账户 id 推出账户种类。
func AccountKind(accountID string) string {
	switch {
	case len(accountID) > 6 && accountID[:6] == "quota:":
		return AccountQuota
	case len(accountID) > 5 && accountID[:5] == "dept:":
		return AccountDepartment
	default:
		return AccountGrant
	}
}

// PathBalance 是准入路径上剩余额度最小的账户（网关预检查用，KTD1）。
type PathBalance struct {
	Kind            string
	AccountID       string
	LimitMicros     *int64
	SettledMicros   int64
	HeldMicros      int64
	RemainingMicros int64
	// QuotaDay 与 ResetAt 只在 Kind=quota 时有意义。
	QuotaDay string
	ResetAt  time.Time
}

// Unlimited 报告路径上是否所有账户都不设上限（只有在没有额度账户时才可能，例如 v0.2 遗留数据）。
func (b PathBalance) Unlimited() bool { return b.LimitMicros == nil }

// PathRemaining 只读地返回授权账户、部门账户与当天额度账户中剩余额度最小的一个。
// 当天的额度账户还不存在时按应有上限、零用量计算。授权所属人员没有部门时返回 ErrNoDepartment。
func (l *Ledger) PathRemaining(ctx context.Context, grantID string) (PathBalance, error) {
	var out PathBalance
	err := l.st.ReadTx(ctx, func(tx *sql.Tx) error {
		var principalID, deptID string
		if err := tx.QueryRowContext(ctx, `SELECT principal_id, department_id FROM grants WHERE id = ?`, grantID).Scan(&principalID, &deptID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrGrantNotFound
			}
			return err
		}
		p, err := loadPrincipal(ctx, tx, principalID)
		if err != nil {
			return err
		}
		if p.DepartmentID == "" {
			return ErrNoDepartment
		}
		accounts, err := loadPathAccounts(ctx, tx, grantID, deptID)
		if err != nil {
			return err
		}
		day := l.Today()
		q, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, QuotaAccountID(principalID, day)))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			limit, err := l.quotaLimit(ctx, tx, principalID, day)
			if err != nil {
				return err
			}
			q = AccountBalance{ID: QuotaAccountID(principalID, day), LimitMicros: &limit}
		case err != nil:
			return err
		}
		accounts = append([]AccountBalance{q}, accounts...)
		best := accounts[0]
		for _, a := range accounts[1:] {
			if a.Remaining() < best.Remaining() {
				best = a
			}
		}
		out = PathBalance{Kind: AccountKind(best.ID), AccountID: best.ID, LimitMicros: best.LimitMicros, SettledMicros: best.SettledMicros,
			HeldMicros: best.HeldMicros, RemainingMicros: best.Remaining()}
		if out.Kind == AccountQuota {
			out.QuotaDay = day
			out.ResetAt, _ = l.ResetAt(day)
		}
		return nil
	})
	return out, err
}

// QuotaOverride 是一次临时提额：在 [StartDay, EndDay]（企业时区的日期，含两端）内每天增加 ExtraMicrosPerDay。
type QuotaOverride struct {
	ID                string
	PrincipalID       string
	ApprovalRequestID string
	ExtraMicrosPerDay int64
	StartDay          string
	EndDay            string
}

// ErrQuotaExtraLimit 表示提额后某一天的有效增加额合计会超过配置上限。
var ErrQuotaExtraLimit = errors.New("ledger: the daily quota increase would exceed the configured maximum")

// ApplyQuotaOverride 在调用方的写事务里生效一次提额（审批最后一级通过时调用，KTD4、KTD8）：
// 写覆盖记录，并把范围内已存在的额度账户（通常只有今天的）上限改为重新计算的值。
// 同一个审批申请重复调用只生效一次（返回 applied=false）。增加额合计超过上限时返回 ErrQuotaExtraLimit 且不写任何行。
func (l *Ledger) ApplyQuotaOverride(ctx context.Context, tx *sql.Tx, o QuotaOverride) (applied bool, err error) {
	if o.ExtraMicrosPerDay <= 0 || o.PrincipalID == "" || o.ApprovalRequestID == "" || o.ID == "" {
		return false, fmt.Errorf("%w: quota override needs an id, a principal, a request and a positive amount", ErrInvalidRequest)
	}
	if _, err := l.ResetAt(o.StartDay); err != nil {
		return false, err
	}
	if _, err := l.ResetAt(o.EndDay); err != nil {
		return false, err
	}
	if o.StartDay > o.EndDay {
		return false, fmt.Errorf("%w: quota override ends before it starts", ErrInvalidRequest)
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM quota_overrides WHERE approval_request_id = ?`, o.ApprovalRequestID).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil
	}
	peak, err := l.peakExtra(ctx, tx, o.PrincipalID, o.StartDay, o.EndDay)
	if err != nil {
		return false, err
	}
	if peak+o.ExtraMicrosPerDay > l.quota.MaxExtraPerDayMicros {
		return false, fmt.Errorf("%w (%d already granted on the busiest day, %d requested, maximum %d)",
			ErrQuotaExtraLimit, peak, o.ExtraMicrosPerDay, l.quota.MaxExtraPerDayMicros)
	}
	nowMs := store.Millis(l.now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO quota_overrides (id, principal_id, approval_request_id, extra_micros_per_day, start_day, end_day, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, o.ID, o.PrincipalID, o.ApprovalRequestID, o.ExtraMicrosPerDay, o.StartDay, o.EndDay, nowMs); err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT quota_day FROM budget_accounts WHERE owner_kind = 'quota' AND principal_id = ? AND quota_day BETWEEN ? AND ?`,
		o.PrincipalID, o.StartDay, o.EndDay)
	if err != nil {
		return false, err
	}
	var days []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			return false, err
		}
		days = append(days, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, d := range days {
		limit, err := l.quotaLimit(ctx, tx, o.PrincipalID, d)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE budget_accounts SET limit_micros = ?, updated_at = ? WHERE id = ?`,
			limit, nowMs, QuotaAccountID(o.PrincipalID, d)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// PeakExtra 返回某人在 [startDay, endDay] 中增加额合计最大的一天的合计（提交提额申请时校验用）。
func (l *Ledger) PeakExtra(ctx context.Context, principalID, startDay, endDay string) (int64, error) {
	return l.peakExtra(ctx, l.st.R, principalID, startDay, endDay)
}

func (l *Ledger) peakExtra(ctx context.Context, q queryer, principalID, startDay, endDay string) (int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT extra_micros_per_day, start_day, end_day FROM quota_overrides
		WHERE principal_id = ? AND start_day <= ? AND end_day >= ?`, principalID, endDay, startDay)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type span struct {
		extra      int64
		start, end string
	}
	var spans []span
	for rows.Next() {
		var s span
		if err := rows.Scan(&s.extra, &s.start, &s.end); err != nil {
			return 0, err
		}
		spans = append(spans, s)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// 合计只在某个覆盖记录的起点（或查询范围的起点）上取到最大值。
	points := []string{startDay}
	for _, s := range spans {
		if s.start > startDay && s.start <= endDay {
			points = append(points, s.start)
		}
	}
	var peak int64
	for _, d := range points {
		var sum int64
		for _, s := range spans {
			if s.start <= d && s.end >= d {
				sum += s.extra
			}
		}
		peak = max(peak, sum)
	}
	return peak, nil
}

// QuotaStatus 是某人某天的额度状态。
type QuotaStatus struct {
	Day             string    `json:"day"`
	LimitMicros     int64     `json:"limit_micros"`
	BaseMicros      int64     `json:"base_micros"`
	ExtraMicros     int64     `json:"extra_micros"`
	SettledMicros   int64     `json:"settled_micros"`
	HeldMicros      int64     `json:"held_micros"`
	RemainingMicros int64     `json:"remaining_micros"`
	ResetAt         time.Time `json:"reset_at"`
	// Overrides 是覆盖今天或以后的提额。
	Overrides []QuotaOverrideView `json:"overrides"`
}

// QuotaOverrideView 是对外展示的提额记录。
type QuotaOverrideView struct {
	ApprovalRequestID string `json:"approval_request_id"`
	ExtraMicrosPerDay int64  `json:"extra_micros_per_day"`
	StartDay          string `json:"start_day"`
	EndDay            string `json:"end_day"`
}

// TodayQuota 返回某人今天的额度状态（今天还没有额度账户时按应有上限、零用量计算）。
func (l *Ledger) TodayQuota(ctx context.Context, principalID string) (QuotaStatus, error) {
	day := l.Today()
	st := QuotaStatus{Day: day, BaseMicros: l.quota.DailyBaseMicros, Overrides: []QuotaOverrideView{}}
	st.ResetAt, _ = l.ResetAt(day)
	err := l.st.ReadTx(ctx, func(tx *sql.Tx) error {
		b, err := scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountCols+` FROM budget_accounts WHERE id = ?`, QuotaAccountID(principalID, day)))
		switch {
		case err == nil:
			st.LimitMicros, st.SettledMicros, st.HeldMicros = *b.LimitMicros, b.SettledMicros, b.HeldMicros
		case errors.Is(err, sql.ErrNoRows):
			if st.LimitMicros, err = l.quotaLimit(ctx, tx, principalID, day); err != nil {
				return err
			}
		default:
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT approval_request_id, extra_micros_per_day, start_day, end_day FROM quota_overrides
			WHERE principal_id = ? AND end_day >= ? ORDER BY start_day, id`, principalID, day)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var o QuotaOverrideView
			if err := rows.Scan(&o.ApprovalRequestID, &o.ExtraMicrosPerDay, &o.StartDay, &o.EndDay); err != nil {
				return err
			}
			if o.StartDay <= day {
				st.ExtraMicros += o.ExtraMicrosPerDay
			}
			st.Overrides = append(st.Overrides, o)
		}
		return rows.Err()
	})
	st.RemainingMicros = max(st.LimitMicros-st.SettledMicros-st.HeldMicros, 0)
	return st, err
}

// DayUsage 是某人（或某团队合计）某一天的额度与用量。
type DayUsage struct {
	Day           string `json:"day"`
	LimitMicros   int64  `json:"limit_micros"`
	SettledMicros int64  `json:"settled_micros"`
	HeldMicros    int64  `json:"held_micros"`
}

// days 返回 [from, to] 的全部日期（最多 366 天）。
func (l *Ledger) days(from, to string) ([]string, error) {
	if _, err := l.ResetAt(from); err != nil {
		return nil, err
	}
	if _, err := l.ResetAt(to); err != nil {
		return nil, err
	}
	if from > to {
		return nil, fmt.Errorf("%w: from %s is after to %s", ErrInvalidRequest, from, to)
	}
	var out []string
	for d := from; d <= to; {
		out = append(out, d)
		if len(out) > 366 {
			return nil, fmt.Errorf("%w: at most 366 days", ErrInvalidRequest)
		}
		next, err := l.AddDays(d, 1)
		if err != nil {
			return nil, err
		}
		d = next
	}
	return out, nil
}

// DailyUsage 返回某人 [from, to] 每天的额度与用量；没有额度账户的日子按应有上限、零用量填充（KTD9）。
func (l *Ledger) DailyUsage(ctx context.Context, principalID, from, to string) ([]DayUsage, error) {
	days, err := l.days(from, to)
	if err != nil {
		return nil, err
	}
	var out []DayUsage
	err = l.st.ReadTx(ctx, func(tx *sql.Tx) error {
		got := map[string]DayUsage{}
		rows, err := tx.QueryContext(ctx, `SELECT quota_day, limit_micros, settled_micros, held_micros FROM budget_accounts
			WHERE owner_kind = 'quota' AND principal_id = ? AND quota_day BETWEEN ? AND ?`, principalID, from, to)
		if err != nil {
			return err
		}
		for rows.Next() {
			var u DayUsage
			if err := rows.Scan(&u.Day, &u.LimitMicros, &u.SettledMicros, &u.HeldMicros); err != nil {
				rows.Close()
				return err
			}
			got[u.Day] = u
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, d := range days {
			u, ok := got[d]
			if !ok {
				limit, err := l.quotaLimit(ctx, tx, principalID, d)
				if err != nil {
					return err
				}
				u = DayUsage{Day: d, LimitMicros: limit}
			}
			out = append(out, u)
		}
		return nil
	})
	return out, err
}

// MemberUsage 是团队里一个人每天的用量。
type MemberUsage struct {
	PrincipalID string     `json:"principal_id"`
	Name        string     `json:"name"`
	Days        []DayUsage `json:"days"`
}

// TeamUsage 是一个团队每天的合计与成员明细。TeamID 为空表示部门里不属于任何团队的人。
type TeamUsage struct {
	TeamID       string        `json:"team_id"`
	TeamName     string        `json:"team_name"`
	DepartmentID string        `json:"department_id"`
	Days         []DayUsage    `json:"days"`
	Members      []MemberUsage `json:"members"`
}

// UsageScope 选择要汇总的团队：All 为全企业；否则 DepartmentID 或 TeamID（二选一）。
type UsageScope struct {
	All          bool
	DepartmentID string
	TeamID       string
}

// TeamUsageByDay 按额度账户上的团队快照汇总 [from, to] 每天的用量（KTD9）。
// 成员包括这段时间里有额度账户的人，以及现在属于这个团队的有效 AI 用户；没有账户的日子按应有上限、零用量填充，
// 账户记在别的团队的日子在这个团队里记为零。团队合计 = 成员之和。
func (l *Ledger) TeamUsageByDay(ctx context.Context, scope UsageScope, from, to string) ([]TeamUsage, error) {
	days, err := l.days(from, to)
	if err != nil {
		return nil, err
	}
	if !scope.All && (scope.DepartmentID == "") == (scope.TeamID == "") {
		return nil, fmt.Errorf("%w: usage scope needs exactly one of all, department or team", ErrInvalidRequest)
	}
	type key struct{ team, dept string }
	var out []TeamUsage
	err = l.st.ReadTx(ctx, func(tx *sql.Tx) error {
		cond, arg := "1 = 1", any(nil)
		switch {
		case scope.TeamID != "":
			cond, arg = "team_id = ?", scope.TeamID
		case scope.DepartmentID != "":
			cond, arg = "department_id = ?", scope.DepartmentID
		}
		args := func(extra ...any) []any {
			if arg == nil {
				return extra
			}
			return append(extra, arg)
		}
		// 每个（团队、成员、日期）的账户值。
		usage := map[key]map[string]map[string]DayUsage{}
		members := map[key]map[string]bool{}
		addMember := func(k key, pid string) {
			if members[k] == nil {
				members[k] = map[string]bool{}
				usage[k] = map[string]map[string]DayUsage{}
			}
			if !members[k][pid] {
				members[k][pid] = true
				usage[k][pid] = map[string]DayUsage{}
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT coalesce(team_id, ''), coalesce(department_id, ''), principal_id, quota_day, limit_micros, settled_micros, held_micros
			FROM budget_accounts WHERE owner_kind = 'quota' AND quota_day BETWEEN ? AND ? AND `+cond, args(from, to)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k key
			var pid string
			var u DayUsage
			if err := rows.Scan(&k.team, &k.dept, &pid, &u.Day, &u.LimitMicros, &u.SettledMicros, &u.HeldMicros); err != nil {
				rows.Close()
				return err
			}
			addMember(k, pid)
			usage[k][pid][u.Day] = u
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		// 现在属于范围内团队的有效 AI 用户（没有用量也列出来）。
		rows, err = tx.QueryContext(ctx, `SELECT coalesce(team_id, ''), department_id, id FROM principals
			WHERE active = 1 AND department_id IS NOT NULL AND `+cond, args()...)
		if err != nil {
			return err
		}
		var current []struct {
			k   key
			pid string
		}
		for rows.Next() {
			var k key
			var pid string
			if err := rows.Scan(&k.team, &k.dept, &pid); err != nil {
				rows.Close()
				return err
			}
			current = append(current, struct {
				k   key
				pid string
			}{k, pid})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		currentTeam := map[string]key{}
		for _, c := range current {
			addMember(c.k, c.pid)
			currentTeam[c.pid] = c.k
		}
		// 某人某天的账户记在别的团队时，这一天在当前团队里记为零（上限也为零，避免重复计算）。
		accountTeam := map[string]map[string]key{}
		for k, byPID := range usage {
			for pid, byDay := range byPID {
				for d := range byDay {
					if accountTeam[pid] == nil {
						accountTeam[pid] = map[string]key{}
					}
					accountTeam[pid][d] = k
				}
			}
		}
		names := map[string]string{}
		teamNames := map[string]string{}
		if err := scanPairs(ctx, tx, `SELECT id, name FROM principals`, names); err != nil {
			return err
		}
		if err := scanPairs(ctx, tx, `SELECT id, name FROM teams`, teamNames); err != nil {
			return err
		}
		keys := make([]key, 0, len(members))
		for k := range members {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].dept != keys[j].dept {
				return keys[i].dept < keys[j].dept
			}
			return keys[i].team < keys[j].team
		})
		for _, k := range keys {
			tu := TeamUsage{TeamID: k.team, TeamName: teamNames[k.team], DepartmentID: k.dept}
			pids := make([]string, 0, len(members[k]))
			for pid := range members[k] {
				pids = append(pids, pid)
			}
			sort.Strings(pids)
			totals := make([]DayUsage, len(days))
			for i, d := range days {
				totals[i].Day = d
			}
			for _, pid := range pids {
				mu := MemberUsage{PrincipalID: pid, Name: names[pid]}
				for i, d := range days {
					u, ok := usage[k][pid][d]
					switch {
					case ok:
					case accountTeam[pid][d] != (key{}) && accountTeam[pid][d] != k:
						u = DayUsage{Day: d}
					case currentTeam[pid] == k:
						limit, err := l.quotaLimit(ctx, tx, pid, d)
						if err != nil {
							return err
						}
						u = DayUsage{Day: d, LimitMicros: limit}
					default:
						u = DayUsage{Day: d}
					}
					mu.Days = append(mu.Days, u)
					totals[i].LimitMicros += u.LimitMicros
					totals[i].SettledMicros += u.SettledMicros
					totals[i].HeldMicros += u.HeldMicros
				}
				tu.Members = append(tu.Members, mu)
			}
			tu.Days = totals
			out = append(out, tu)
		}
		return nil
	})
	return out, err
}

func scanPairs(ctx context.Context, tx *sql.Tx, q string, into map[string]string) error {
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		into[k] = v
	}
	return rows.Err()
}
