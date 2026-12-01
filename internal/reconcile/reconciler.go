// Package reconcile 实现 KTD6 的清扫与对账（U12）：
//
//   - 启动清扫：进程刚启动时 manager 为空，所有 held 预留立即判定（无 attempt → released 并打开复核项；
//     有 attempt → usage_unknown，缺少证据的 attempt 原因为 crash_no_evidence）；
//   - 周期清扫：held 超过阈值且 manager 中没有心跳的预留，按同样规则判定；
//   - 对账：宽限期后查询 Bifrost 日志。只有同时满足 request id、VK、metadata.jev_request_id、模型与时间窗口的
//     日志行才算证据；只有 status=success 的行的 usage 视为 provider 回报（内容日志关闭时 Bifrost 会丢失估算标记）。
//     有确定 usage 就按实际结算或写 late_usage 调整；否则临时结算；
//   - 成本一致性：逐 attempt 比较账本费用与 Bifrost 日志费用，超出 1 micro-USD 容差时打开 cost_mismatch，绝不自动调整。
package reconcile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"jevrouting/internal/bifrostadmin"
	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

// Logs 是对账器需要的 Bifrost 日志查询能力。
type Logs interface {
	ListLogs(ctx context.Context, q url.Values) ([]bifrostadmin.LogRow, error)
}

// Logger 是对账器的日志接口。
type Logger interface {
	Warn(msg string, args ...any)
}

// Config 配置对账器。
type Config struct {
	// Grace 是未知 usage 的宽限期：之前不查询、不临时结算（Bifrost 日志异步写入）。
	Grace time.Duration
	// SweepThreshold 是周期清扫的阈值：max(provider 超时, 流空闲超时, 最长流时长) + 宽限期。
	SweepThreshold time.Duration
	// ClockSkew 是匹配日志行时间窗口的容差。
	ClockSkew time.Duration
	// CostCheckDelay 是成本一致性检查等待日志落盘的时间。
	CostCheckDelay time.Duration
	// BatchSize 是每轮处理的最大 reservation 数。
	BatchSize int
}

// Report 汇总一轮清扫与对账。
type Report struct {
	SweptReleased    int `json:"swept_released"`
	SweptUnknown     int `json:"swept_usage_unknown"`
	Resolved         int `json:"resolved_with_usage"`
	Provisional      int `json:"provisional"`
	AcceptedReleases int `json:"accepted_releases"`
	EvidenceMismatch int `json:"evidence_mismatches"`
	CostChecked      int `json:"cost_checked"`
	CostMismatch     int `json:"cost_mismatches"`
	Errors           int `json:"errors"`
}

// Reconciler 执行清扫与对账。
type Reconciler struct {
	st     *store.Store
	led    *ledger.Ledger
	logs   Logs
	now    func() time.Time
	cfg    Config
	active func(id string) bool
	log    Logger

	mu sync.Mutex
	// last 是最近一次周期运行的结果（开发者看板，KTD11），受 lastMu 保护。
	lastMu  sync.Mutex
	last    LastRun
	running atomic.Bool
	// 成本检查的复合游标 (finalized_at, reservation_id, attempt_no)，避免同毫秒行在批次边界被跳过。
	costMark    int64
	costMarkRes string
	costMarkNo  int
	// 日志尚未可见或缺 cost 的 attempt 暂存于此，后续轮次重试，超过 maxCostRetries 轮后放弃。
	costRetry map[string]*costItem
}

const maxCostRetries = 10

// New 创建对账器；active 报告请求是否仍在 manager 中有心跳（可为 nil）。
func New(st *store.Store, led *ledger.Ledger, logs Logs, now func() time.Time, cfg Config, active func(string) bool, log Logger) *Reconciler {
	if now == nil {
		now = time.Now
	}
	if cfg.ClockSkew <= 0 {
		cfg.ClockSkew = time.Minute
	}
	if cfg.CostCheckDelay <= 0 {
		cfg.CostCheckDelay = 30 * time.Second
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 200
	}
	return &Reconciler{st: st, led: led, logs: logs, now: func() time.Time { return now().UTC() }, cfg: cfg, active: active, log: log}
}

func (r *Reconciler) warn(format string, args ...any) {
	if r.log != nil {
		r.log.Warn("[reconcile] "+format, args...)
	}
}

// StartupSweep 在监听器启动之前判定所有 held 预留（KTD23 只涉及账本的启动清扫）。
func (r *Reconciler) StartupSweep(ctx context.Context) (Report, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var rep Report
	// 启动清扫须处理全部 held 预留，按 (created_at, id) 游标分批直到取尽。
	var cur sweepCursor
	for {
		n, next, err := r.sweepBatch(ctx, time.Time{}, false, cur, &rep)
		if err != nil {
			return rep, err
		}
		if n < r.cfg.BatchSize {
			return rep, nil
		}
		cur = next
	}
}

// ErrRunning 表示已有一轮对账在运行（手动触发不排队，KTD15）。
var ErrRunning = errors.New("reconcile: a run is already in progress")

// LastRun 是最近一次运行的摘要。
type LastRun struct {
	At       time.Time `json:"at"`
	Duration string    `json:"duration"`
	Report   Report    `json:"report"`
	Error    string    `json:"error,omitempty"`
}

// Last 返回最近一次运行的摘要（还没运行过时 At 为零值）。
func (r *Reconciler) Last() LastRun {
	r.lastMu.Lock()
	defer r.lastMu.Unlock()
	return r.last
}

// TryRunOnce 与 RunOnce 相同，但已有一轮在运行时立即返回 ErrRunning（控制面的手动触发用它）。
func (r *Reconciler) TryRunOnce(ctx context.Context) (Report, error) {
	if !r.mu.TryLock() {
		return Report{}, ErrRunning
	}
	defer r.mu.Unlock()
	return r.runLocked(ctx)
}

// RunOnce 执行一轮周期清扫、对账与成本一致性检查（等待正在进行的一轮结束）。
func (r *Reconciler) RunOnce(ctx context.Context) (Report, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runLocked(ctx)
}

func (r *Reconciler) runLocked(ctx context.Context) (rep Report, err error) {
	start := time.Now()
	defer func() {
		lr := LastRun{At: r.now(), Duration: time.Since(start).Round(time.Millisecond).String(), Report: rep}
		if err != nil {
			lr.Error = err.Error()
		}
		r.lastMu.Lock()
		r.last = lr
		r.lastMu.Unlock()
	}()
	now := r.now()
	if err := r.sweep(ctx, now.Add(-r.cfg.SweepThreshold), true, &rep); err != nil {
		return rep, err
	}
	if err := r.reconcile(ctx, now, &rep); err != nil {
		return rep, err
	}
	if r.logs != nil {
		if err := r.costCheck(ctx, now, &rep); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// Running 报告周期运行是否已经启动且尚未结束（就绪检查）。
func (r *Reconciler) Running() bool { return r.running.Load() }

// Run 周期运行直到 ctx 结束；先完整运行一次（KTD23）。
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	r.running.Store(true)
	defer r.running.Store(false)
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if rep, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			r.warn("run: %v", err)
		} else if rep.Errors > 0 {
			r.warn("run finished with %d item errors: %+v", rep.Errors, rep)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (r *Reconciler) ids(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := r.st.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// sweep 判定 held 预留。olderThan 为零值表示全部（启动清扫）；respectHeartbeat 时跳过 manager 中仍活动的请求。
// 必须分批取尽直到不足一批：否则前一批全被活跃长流占用时，后续孤儿 held 预留会被永远饿死。
func (r *Reconciler) sweep(ctx context.Context, olderThan time.Time, respectHeartbeat bool, rep *Report) error {
	var cur sweepCursor
	for {
		n, next, err := r.sweepBatch(ctx, olderThan, respectHeartbeat, cur, rep)
		if err != nil {
			return err
		}
		if n < r.cfg.BatchSize {
			return nil
		}
		cur = next
	}
}

// sweepCursor 是清扫分批的 (created_at, id) 游标；零值表示从头开始。
type sweepCursor struct {
	set       bool
	createdAt int64
	id        string
}

// sweepBatch 处理一个批次，返回本批取到的行数与下一批游标。
func (r *Reconciler) sweepBatch(ctx context.Context, olderThan time.Time, respectHeartbeat bool, cur sweepCursor, rep *Report) (int, sweepCursor, error) {
	q := `SELECT id, created_at FROM reservations WHERE state = 'held'`
	var args []any
	if !olderThan.IsZero() {
		q += ` AND created_at < ?`
		args = append(args, store.Millis(olderThan))
	}
	if cur.set {
		q += ` AND (created_at > ? OR (created_at = ? AND id > ?))`
		args = append(args, cur.createdAt, cur.createdAt, cur.id)
	}
	args = append(args, r.cfg.BatchSize)
	rows, err := r.st.R.QueryContext(ctx, q+` ORDER BY created_at, id LIMIT ?`, args...)
	if err != nil {
		return 0, cur, err
	}
	var ids []string
	next := cur
	for rows.Next() {
		var id string
		var created int64
		if err := rows.Scan(&id, &created); err != nil {
			rows.Close()
			return 0, cur, err
		}
		ids = append(ids, id)
		next = sweepCursor{set: true, createdAt: created, id: id}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, cur, err
	}
	rows.Close()
	for _, id := range ids {
		if respectHeartbeat && r.active != nil && r.active(id) {
			continue
		}
		res, err := r.led.Finalize(ctx, ledger.FinalizeRequest{ReservationID: id, DefaultAmbiguousReason: "crash_no_evidence",
			SweepReason: ledger.SweepReasonNoAttempts})
		if err != nil {
			rep.Errors++
			r.warn("sweep %s: %v", id, err)
			continue
		}
		if res.AlreadyFinal {
			continue
		}
		switch res.State {
		case ledger.StateReleased:
			rep.SweptReleased++
		case ledger.StateUsageUnknown:
			rep.SweptUnknown++
		}
		r.syncTrace(ctx, id)
	}
	return len(ids), next, nil
}

type resInfo struct {
	ID        string
	State     string
	VKID      string
	CreatedAt time.Time
}

type attemptInfo struct {
	No           int
	Model        string
	State        string
	DispatchedAt time.Time
	CompletedAt  *time.Time
	LogID        string
}

func (r *Reconciler) load(ctx context.Context, id string) (resInfo, []attemptInfo, error) {
	var ri resInfo
	var vk sql.NullString
	var created int64
	err := r.st.R.QueryRowContext(ctx, `SELECT r.id, r.state, g.vk_id, r.created_at FROM reservations r JOIN grants g ON g.id = r.grant_id WHERE r.id = ?`, id).
		Scan(&ri.ID, &ri.State, &vk, &created)
	if err != nil {
		return ri, nil, err
	}
	ri.VKID, ri.CreatedAt = vk.String, store.FromMillis(created)
	rows, err := r.st.R.QueryContext(ctx, `SELECT attempt_no, model, usage_state, dispatched_at, completed_at, coalesce(bifrost_log_id, '')
		FROM attempts WHERE reservation_id = ? ORDER BY attempt_no`, id)
	if err != nil {
		return ri, nil, err
	}
	defer rows.Close()
	var out []attemptInfo
	for rows.Next() {
		var a attemptInfo
		var dispatched int64
		var completed sql.NullInt64
		if err := rows.Scan(&a.No, &a.Model, &a.State, &dispatched, &completed, &a.LogID); err != nil {
			return ri, nil, err
		}
		a.DispatchedAt = store.FromMillis(dispatched)
		if completed.Valid {
			t := store.FromMillis(completed.Int64)
			a.CompletedAt = &t
		}
		out = append(out, a)
	}
	return ri, out, rows.Err()
}

// reconcile 处理宽限期已过的 open usage_unknown 对账项。
func (r *Reconciler) reconcile(ctx context.Context, now time.Time, rep *Report) error {
	// 新的 usage_unknown 优先；已 provisional 的对账项按 min(ri.updated_at) 轮转排序并在检查后推进 updated_at，
	// 避免超出一批的 provisional 积压永久饿死靠后的迟到 usage 检查。
	ids, err := r.ids(ctx, `SELECT ri.reservation_id FROM reconciliation_items ri JOIN reservations rs ON rs.id = ri.reservation_id
		WHERE ri.kind = 'usage_unknown' AND ri.status = 'open' AND ri.created_at <= ?
		GROUP BY ri.reservation_id ORDER BY (rs.state = 'provisional'), min(ri.updated_at) ASC, ri.reservation_id ASC LIMIT ?`,
		store.Millis(now.Add(-r.cfg.Grace)), r.cfg.BatchSize)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := r.reconcileOne(ctx, id, rep); err != nil {
			rep.Errors++
			r.warn("reconcile %s: %v", id, err)
		}
		r.touchOpenUsageItems(ctx, id, now)
		r.syncTrace(ctx, id)
	}
	return nil
}

// touchOpenUsageItems 在本轮检查完成后推进仍处于 open 的 usage_unknown 项的 updated_at，
// 使 provisional 队列按 FIFO 轮转，不改变 created_at 宽限期基准。
func (r *Reconciler) touchOpenUsageItems(ctx context.Context, resID string, now time.Time) {
	if _, err := r.st.W.ExecContext(ctx, `UPDATE reconciliation_items SET updated_at = ?
		WHERE reservation_id = ? AND kind = 'usage_unknown' AND status = 'open'`, store.Millis(now), resID); err != nil {
		r.warn("touch reconciliation_items %s: %v", resID, err)
	}
}

func (r *Reconciler) reconcileOne(ctx context.Context, id string, rep *Report) error {
	ri, attempts, err := r.load(ctx, id)
	if err != nil {
		return err
	}
	switch ri.State {
	case ledger.StateUsageUnknown, ledger.StateProvisional:
		for _, a := range attempts {
			if a.State != ledger.UsageAmbiguous {
				continue
			}
			row, err := r.evidence(ctx, ri, &a)
			if err != nil {
				return err
			}
			if row == nil {
				continue
			}
			if _, err := r.led.ResolveAttempt(ctx, ledger.ResolveRequest{ReservationID: id, AttemptNo: a.No,
				PromptTokens: row.TokenUsage.PromptTokens, CompletionTokens: row.TokenUsage.CompletionTokens, BifrostLogID: row.ID}); err != nil {
				return err
			}
			rep.Resolved++
			if err := r.queueCostCheck(ctx, id, a.No); err != nil {
				return err
			}
		}
		var state string
		if err := r.st.R.QueryRowContext(ctx, `SELECT state FROM reservations WHERE id = ?`, id).Scan(&state); err != nil {
			return err
		}
		if state == ledger.StateUsageUnknown {
			if _, err := r.led.ProvisionalSettle(ctx, id); err != nil {
				return err
			}
			rep.Provisional++
		}
		return nil

	case ledger.StateReleased:
		// 清扫释放、没有 attempt 的预留：复核 Bifrost 日志，发现成功调用则按实际补记，否则接受释放结果。
		row, err := r.evidence(ctx, ri, nil)
		if err != nil {
			return err
		}
		if row != nil {
			if _, err := r.led.ResolveAttempt(ctx, ledger.ResolveRequest{ReservationID: id, AttemptNo: row.FallbackIndex,
				Model: row.Provider + "/" + row.Model, PromptTokens: row.TokenUsage.PromptTokens,
				CompletionTokens: row.TokenUsage.CompletionTokens, BifrostLogID: row.ID}); err != nil {
				return err
			}
			rep.Resolved++
			return r.queueCostCheck(ctx, id, row.FallbackIndex)
		}
		items, err := r.ids(ctx, `SELECT id FROM reconciliation_items WHERE reservation_id = ? AND kind = 'usage_unknown' AND status = 'open'`, id)
		if err != nil {
			return err
		}
		for _, item := range items {
			if _, err := r.led.ResolveItem(ctx, ledger.ItemAction{ItemID: item, ActorKind: store.ActorSystem, ActorID: ledger.ActorReconciler,
				Reason: "no matching successful Bifrost log after the grace period"}); err != nil && !errors.Is(err, ledger.ErrItemNotOpen) {
				return err
			}
			rep.AcceptedReleases++
		}
		return nil
	default:
		return nil
	}
}

// evidence 查询并校验某个 attempt（a 为 nil 时表示清扫释放、没有 attempt 的预留）的 Bifrost 日志证据。
// 不满足匹配不变量的行被忽略并记录 evidence_mismatch；只有 status=success 且带 usage 的匹配行才返回。
func (r *Reconciler) evidence(ctx context.Context, ri resInfo, a *attemptInfo) (*bifrostadmin.LogRow, error) {
	if r.logs == nil {
		return nil, nil
	}
	var queries []url.Values
	switch {
	case a != nil && a.LogID != "":
		queries = append(queries, url.Values{"request_id": {a.LogID}})
	case a != nil && a.No == 0:
		queries = append(queries, url.Values{"request_id": {ri.ID}})
	case a != nil:
		queries = append(queries, url.Values{"parent_request_id": {ri.ID}, "limit": {"100"}})
	default:
		queries = append(queries, url.Values{"request_id": {ri.ID}}, url.Values{"parent_request_id": {ri.ID}, "limit": {"100"}})
	}
	from, to := ri.CreatedAt.Add(-r.cfg.ClockSkew), ri.CreatedAt.Add(r.cfg.SweepThreshold+r.cfg.ClockSkew)
	if a != nil {
		from = a.DispatchedAt.Add(-r.cfg.ClockSkew)
		if a.CompletedAt != nil {
			to = a.CompletedAt.Add(r.cfg.ClockSkew)
		}
	}
	for _, q := range queries {
		rows, err := r.logs.ListLogs(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("bifrost logs: %w", err)
		}
		for i := range rows {
			row := &rows[i]
			if a != nil && row.FallbackIndex != a.No {
				continue // 同一请求的其他 attempt 行
			}
			if why := mismatch(row, ri, a, from, to); why != "" {
				if err := r.recordMismatch(ctx, ri.ID, a, row.ID, why); err != nil {
					return nil, err
				}
				continue
			}
			if row.Status == "success" && row.TokenUsage != nil && row.TokenUsage.PromptTokens+row.TokenUsage.CompletionTokens > 0 {
				return row, nil
			}
		}
	}
	return nil, nil
}

// mismatch 返回日志行不满足 KTD6 匹配不变量的原因；空字符串表示匹配。
func mismatch(row *bifrostadmin.LogRow, ri resInfo, a *attemptInfo, from, to time.Time) string {
	switch {
	case row.VirtualKeyID == nil || ri.VKID == "" || *row.VirtualKeyID != ri.VKID:
		return "virtual_key_id"
	case fmt.Sprint(row.Metadata["jev_request_id"]) != ri.ID:
		return "metadata.jev_request_id"
	case row.FallbackIndex == 0 && row.ID != ri.ID && (a == nil || a.LogID == "" || row.ID != a.LogID):
		return "request_id"
	case row.FallbackIndex > 0 && (row.ParentRequestID == nil || *row.ParentRequestID != ri.ID):
		return "parent_request_id"
	case a != nil && row.Provider+"/"+row.Model != a.Model:
		return "model"
	case row.Timestamp.Before(from) || row.Timestamp.After(to):
		return "timestamp"
	}
	return ""
}

func (r *Reconciler) recordMismatch(ctx context.Context, resID string, a *attemptInfo, logID, field string) error {
	var attemptNo any
	if a != nil {
		attemptNo = a.No
	}
	return r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reconciliation_items WHERE reservation_id = ? AND kind = 'evidence_mismatch'
			AND json_extract(details_json, '$.log_id') = ?`, resID, logID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		details, _ := json.Marshal(map[string]string{"log_id": logID, "field": field})
		nowMs := store.Millis(r.now())
		_, err := tx.ExecContext(ctx, `INSERT INTO reconciliation_items (id, reservation_id, attempt_no, kind, reason, status, details_json, created_at, updated_at)
			VALUES (?, ?, ?, 'evidence_mismatch', ?, 'open', ?, ?, ?)`, store.NewID(), resID, attemptNo, "log row "+field+" mismatch", string(details), nowMs, nowMs)
		return err
	})
}

type costItem struct {
	res, model, logID, vk string
	no                    int
	cost, finalized       int64
	tries                 int
}

func (it *costItem) key() string { return fmt.Sprintf("%s#%d", it.res, it.no) }

// queueCostCheck 把经对账补记为 reported 的 attempt 放入成本检查重试表。这类 attempt 在预留的 finalized_at
// 之后才有实际 usage，按 finalized_at 推进的成本检查游标可能已经越过它，不放入重试表就永远不会被比对（KTD9）。
func (r *Reconciler) queueCostCheck(ctx context.Context, resID string, attemptNo int) error {
	it := &costItem{res: resID, no: attemptNo}
	err := r.st.R.QueryRowContext(ctx, `SELECT a.model, a.cost_micros, a.bifrost_log_id, coalesce(g.vk_id, ''), coalesce(r.finalized_at, 0)
		FROM attempts a JOIN reservations r ON r.id = a.reservation_id JOIN grants g ON g.id = r.grant_id
		WHERE a.reservation_id = ? AND a.attempt_no = ? AND a.usage_state = 'reported' AND a.bifrost_log_id IS NOT NULL AND a.cost_micros IS NOT NULL`,
		resID, attemptNo).Scan(&it.model, &it.cost, &it.logID, &it.vk, &it.finalized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.costRetry == nil {
		r.costRetry = map[string]*costItem{}
	}
	r.costRetry[it.key()] = it
	return nil
}

// checkCostItem 比对一个 attempt，返回是否拿到了可比对的日志行。
func (r *Reconciler) checkCostItem(ctx context.Context, it *costItem, rep *Report) (bool, error) {
	logs, err := r.logs.ListLogs(ctx, url.Values{"request_id": {it.logID}})
	if err != nil {
		return false, fmt.Errorf("bifrost logs: %w", err)
	}
	checked := false
	for _, row := range logs {
		if row.ID != it.logID || row.Cost == nil || row.VirtualKeyID == nil || *row.VirtualKeyID != it.vk {
			continue
		}
		checked = true
		rep.CostChecked++
		bifrost := int64(math.Round(*row.Cost * 1e6))
		if diff := it.cost - bifrost; diff > 1 || diff < -1 {
			if err := r.recordCostMismatch(ctx, it.res, it.no, it.cost, *row.Cost); err != nil {
				return checked, err
			}
			rep.CostMismatch++
		}
	}
	return checked, nil
}

// costCheck 比较已结算 attempt 的账本费用与 Bifrost 日志费用（KTD9，容差每请求 1 micro-USD）。
func (r *Reconciler) costCheck(ctx context.Context, now time.Time, rep *Report) error {
	// 先重试此前日志未就绪的 attempt。
	for key, it := range r.costRetry {
		ok, err := r.checkCostItem(ctx, it, rep)
		if err != nil {
			return err
		}
		it.tries++
		if ok || it.tries >= maxCostRetries {
			delete(r.costRetry, key)
		}
	}
	rows, err := r.st.R.QueryContext(ctx, `SELECT a.reservation_id, a.attempt_no, a.model, a.cost_micros, a.bifrost_log_id, coalesce(g.vk_id, ''), r.finalized_at
		FROM attempts a JOIN reservations r ON r.id = a.reservation_id JOIN grants g ON g.id = r.grant_id
		WHERE a.usage_state = 'reported' AND a.bifrost_log_id IS NOT NULL AND r.finalized_at <= ?
		AND (r.finalized_at > ? OR (r.finalized_at = ? AND (a.reservation_id > ? OR (a.reservation_id = ? AND a.attempt_no > ?))))
		ORDER BY r.finalized_at, a.reservation_id, a.attempt_no LIMIT ?`,
		store.Millis(now.Add(-r.cfg.CostCheckDelay)), r.costMark, r.costMark, r.costMarkRes, r.costMarkRes, r.costMarkNo, r.cfg.BatchSize)
	if err != nil {
		return err
	}
	var items []*costItem
	for rows.Next() {
		it := &costItem{}
		if err := rows.Scan(&it.res, &it.no, &it.model, &it.cost, &it.logID, &it.vk, &it.finalized); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, it := range items {
		ok, err := r.checkCostItem(ctx, it, rep)
		if err != nil {
			return err
		}
		if !ok {
			if r.costRetry == nil {
				r.costRetry = map[string]*costItem{}
			}
			r.costRetry[it.key()] = it
		}
		r.costMark, r.costMarkRes, r.costMarkNo = it.finalized, it.res, it.no
	}
	return nil
}

func (r *Reconciler) recordCostMismatch(ctx context.Context, resID string, attemptNo int, ledgerMicros int64, bifrostUSD float64) error {
	return r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM reconciliation_items WHERE reservation_id = ? AND attempt_no = ? AND kind = 'cost_mismatch'`,
			resID, attemptNo).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		details, _ := json.Marshal(map[string]any{"ledger_micros": ledgerMicros, "bifrost_usd": bifrostUSD})
		nowMs := store.Millis(r.now())
		_, err := tx.ExecContext(ctx, `INSERT INTO reconciliation_items (id, reservation_id, attempt_no, kind, reason, status, details_json, created_at, updated_at)
			VALUES (?, ?, ?, 'cost_mismatch', 'ledger cost differs from Bifrost log cost beyond 1 micro-USD', 'open', ?, ?, ?)`,
			store.NewID(), resID, attemptNo, string(details), nowMs, nowMs)
		return err
	})
}

// syncTrace 把 reservation 的结算状态与金额同步到请求追踪，严禁将 usage_unknown 或未定价成本覆写为 $0。
func (r *Reconciler) syncTrace(ctx context.Context, id string) {
	err := r.st.WriteTx(ctx, func(tx *sql.Tx) error {
		var state string
		var settledMicros int64
		if err := tx.QueryRowContext(ctx, `SELECT state, settled_micros FROM reservations WHERE id = ?`, id).
			Scan(&state, &settledMicros); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}

		var pricedReportedCount, unpricedCount int
		if err := tx.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(CASE WHEN usage_state = 'reported' AND pricing_known = 1 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN pricing_known = 0 THEN 1 ELSE 0 END), 0)
			FROM attempts WHERE reservation_id = ?`, id).
			Scan(&pricedReportedCount, &unpricedCount); err != nil {
			return err
		}

		// 若预留停留在 usage_unknown/held（无用量结论），或存在未配置单价的 attempt 且无已定价 reported attempt，
		// 则成本必须保持未知（cost_micros=NULL, cost_unknown=1），禁止写为 $0；有单价的 provisional 仍同步冻结上限或计算值。
		costUnknown := state == ledger.StateUsageUnknown || state == ledger.StateHeld ||
			(unpricedCount > 0 && pricedReportedCount == 0)

		var costArg any = settledMicros
		unknownInt := 0
		if costUnknown {
			costArg = nil
			unknownInt = 1
		}
		_, err := tx.ExecContext(ctx, `UPDATE request_traces SET settlement_state = ?, cost_micros = ?, cost_unknown = ? WHERE jev_request_id = ?`,
			state, costArg, unknownInt, id)
		return err
	})
	if err != nil {
		r.warn("sync trace %s: %v", id, err)
	}
}
