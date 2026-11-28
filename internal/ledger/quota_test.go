package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jevrouting/internal/store"
)

const usd = 1_000_000 // 1 美元 = 1,000,000 micro-USD

var shanghai = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		panic(err)
	}
	return loc
}()

func stdCand(w int64) Candidate {
	return Candidate{Model: "mockllm/std-plus", Tier: "std", Chain: chainOf("mockllm/std-plus", stdPrice), ReserveMicros: w}
}

// quotaFixture 是授权账户不设上限、只受每日额度约束的账本（v0.3 的默认 Key，KTD5）。
func quotaFixture(t *testing.T, base int64, loc *time.Location) *fixture {
	t.Helper()
	f := newFixture(t, 1)
	f.exec(`UPDATE budget_accounts SET limit_micros = NULL WHERE id = 'grant:g-1'`)
	f.exec(`UPDATE grants SET expires_at = ? WHERE id = 'g-1'`, store.Millis(f.clock.Now().Add(365*24*time.Hour)))
	f.l = f.l.WithQuota(QuotaConfig{DailyBaseMicros: base, MaxExtraPerDayMicros: 200 * usd, Location: loc})
	return f
}

// spend 准入并按 strong 价格结算出恰好 cost 的费用（输出 token × 20 micro-USD）。
func (f *fixture) spend(resID string, cost int64) {
	f.t.Helper()
	if cost%20 != 0 {
		f.t.Fatalf("cost %d must be a multiple of 20", cost)
	}
	f.mustAdmit(resID, strongCand(cost))
	f.register(resID, 0, "mockllm/strong-pro")
	f.finalize(resID, reported(0, 0, cost/20))
}

func (f *fixture) quotaBalance(day string) AccountBalance {
	f.t.Helper()
	b, err := f.l.Balance(f.ctx, QuotaAccountID("alice", day))
	if err != nil {
		f.t.Fatalf("quota account for %s: %v", day, err)
	}
	return b
}

func TestFirstAdmissionOfTheDayCreatesTheQuotaAccount(t *testing.T) {
	f := quotaFixture(t, 25*usd, time.UTC)
	if n := f.count(`SELECT count(*) FROM budget_accounts WHERE owner_kind = 'quota'`); n != 0 {
		t.Fatalf("quota accounts before any request: %d", n)
	}
	a := f.mustAdmit("r1", cheapCand(100))
	if a.QuotaDay != "2026-11-27" || a.Accounts[0].ID != "quota:alice:2026-11-27" || *a.Accounts[0].LimitMicros != 25*usd {
		t.Fatalf("admission = %+v", a)
	}
	f.mustAdmit("r2", cheapCand(100))
	if n := f.count(`SELECT count(*) FROM budget_accounts WHERE owner_kind = 'quota'`); n != 1 {
		t.Fatalf("quota accounts after two requests on the same day: %d", n)
	}
	var principal, day, dept string
	f.st.R.QueryRow(`SELECT principal_id, quota_day, department_id FROM budget_accounts WHERE id = 'quota:alice:2026-11-27'`).Scan(&principal, &day, &dept)
	if principal != "alice" || day != "2026-11-27" || dept != "platform" {
		t.Fatalf("quota account snapshot: %s %s %s", principal, day, dept)
	}
	var resPrincipal, resDay string
	f.st.R.QueryRow(`SELECT principal_id, quota_day FROM reservations WHERE id = 'r1'`).Scan(&resPrincipal, &resDay)
	if resPrincipal != "alice" || resDay != "2026-11-27" {
		t.Fatalf("reservation snapshot: %s %s", resPrincipal, resDay)
	}
	if b := f.quotaBalance("2026-11-27"); b.HeldMicros != 200 {
		t.Fatalf("quota held = %d, want 200", b.HeldMicros)
	}
	f.verifyClean()
}

// AE1：今天已用 $24.50、冻结 $0.30；强档放不下，降到标准档；都放不下时报告当日额度。
func TestDailyQuotaDowngradesThenRejects(t *testing.T) {
	f := quotaFixture(t, 25*usd, shanghai)
	f.spend("r-used", 24_500_000)
	f.mustAdmit("r-held", cheapCand(300_000))
	b := f.quotaBalance("2026-11-27")
	if b.SettledMicros != 24_500_000 || b.HeldMicros != 300_000 {
		t.Fatalf("quota before AE1 = %+v", b)
	}
	a, err := f.admit("r-ae1", "strong", strongCand(800_000), stdCand(150_000), cheapCand(60_000))
	if err != nil || a.Chosen.Tier != "std" || !a.Downgraded {
		t.Fatalf("AE1 admission = %+v err %v, want std and downgraded", a, err)
	}
	_, err = f.admit("r-none", "strong", strongCand(800_000), stdCand(150_000), cheapCand(60_000))
	be, ok := IsBudgetInsufficient(err)
	if !ok {
		t.Fatalf("err = %v, want budget insufficient", err)
	}
	wantReset := time.Date(2026, 11, 28, 0, 0, 0, 0, shanghai)
	if be.Kind != AccountQuota || be.AccountID != "quota:alice:2026-11-27" || be.QuotaDay != "2026-11-27" || !be.ResetAt.Equal(wantReset) ||
		be.RemainingMicros != 50_000 || be.RequiredMicros != 60_000 || be.LimitMicros != 25*usd {
		t.Fatalf("insufficient = %+v (reset %s)", be, be.ResetAt)
	}
	if n := f.count(`SELECT count(*) FROM reservations WHERE id = 'r-none'`); n != 0 {
		t.Fatal("a rejected admission wrote a reservation")
	}
	f.verifyClean()
}

// 并发：50 个协程同时为同一人员准入，冻结额合计不超过当日上限；全部结算后零漂移。
func TestConcurrentAdmissionsNeverExceedTheDailyQuota(t *testing.T) {
	const w = 1 * usd
	f := quotaFixture(t, 25*usd, time.UTC)
	var ok, insufficient atomic.Int64
	var admitted sync.Map
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("r-%02d", i)
			_, err := f.admit(id, "cheap", cheapCand(w))
			switch {
			case err == nil:
				ok.Add(1)
				admitted.Store(id, true)
			case isInsufficient(err):
				insufficient.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 25 || insufficient.Load() != 25 {
		t.Fatalf("admitted %d, insufficient %d; want 25/25", ok.Load(), insufficient.Load())
	}
	if b := f.quotaBalance("2026-11-27"); b.HeldMicros != 25*w {
		t.Fatalf("quota held = %d, want %d", b.HeldMicros, 25*w)
	}
	var settled int64
	admitted.Range(func(k, _ any) bool {
		f.register(k.(string), 0, "mockllm/cheap-mini")
		settled += f.finalize(k.(string), reported(0, 1000, 1000)).SettledMicros
		return true
	})
	b := f.quotaBalance("2026-11-27")
	if b.HeldMicros != 0 || b.SettledMicros != settled {
		t.Fatalf("quota after settlement = %+v, want settled %d", b, settled)
	}
	f.verifyClean()
}

// 跨午夜：23:59:59 准入、次日 00:00:05 结算，费用计入前一天；次日的新请求使用新账户与完整额度。
func TestCostBelongsToTheAdmissionDay(t *testing.T) {
	f := quotaFixture(t, 25*usd, shanghai)
	f.clock.t = time.Date(2026, 11, 27, 23, 59, 59, 0, shanghai)
	a := f.mustAdmit("r-late", strongCand(2*usd))
	if a.QuotaDay != "2026-11-27" {
		t.Fatalf("quota day = %s", a.QuotaDay)
	}
	f.clock.Advance(6 * time.Second)
	f.register("r-late", 0, "mockllm/strong-pro")
	res := f.finalize("r-late", reported(0, 0, 50_000)) // 50,000 × 20 = $1
	if res.SettledMicros != 1*usd {
		t.Fatalf("settled = %d", res.SettledMicros)
	}
	if b := f.quotaBalance("2026-11-27"); b.SettledMicros != 1*usd || b.HeldMicros != 0 {
		t.Fatalf("previous day's account = %+v", b)
	}
	a = f.mustAdmit("r-next", strongCand(2*usd))
	if a.QuotaDay != "2026-11-28" || a.Accounts[0].ID != "quota:alice:2026-11-28" {
		t.Fatalf("next day's admission = %+v", a)
	}
	if b := f.quotaBalance("2026-11-28"); b.SettledMicros != 0 || b.HeldMicros != 2*usd || *b.LimitMicros != 25*usd {
		t.Fatalf("new day's account = %+v", b)
	}
	f.verifyClean()
}

func (f *fixture) approvalRequest(id string) {
	f.t.Helper()
	f.exec(`INSERT INTO approval_requests (id, kind, requester_id, department_id, payload_json, amount_micros, reason, status, current_step, total_steps,
		created_at, updated_at, decided_at) VALUES (?, 'quota_increase', 'alice', 'platform', '{}', 1, '需要更多额度', 'approved', 0, 1, 0, 0, 0)`, id)
}

func (f *fixture) applyOverride(o QuotaOverride) (bool, error) {
	var applied bool
	err := f.st.WriteTx(f.ctx, func(tx *sql.Tx) error {
		var err error
		applied, err = f.l.ApplyQuotaOverride(f.ctx, tx, o)
		return err
	})
	return applied, err
}

// AE2：每天 +$20、持续 3 天；今天立即生效，接下来两天新建的账户也包含它，第四天恢复 $25。
func TestQuotaOverrideAppliesNowAndExpiresByItself(t *testing.T) {
	f := quotaFixture(t, 25*usd, shanghai)
	f.mustAdmit("r1", cheapCand(100))
	f.approvalRequest("ar-1")
	end, _ := f.l.AddDays("2026-11-27", 2)
	o := QuotaOverride{ID: "qo-1", PrincipalID: "alice", ApprovalRequestID: "ar-1", ExtraMicrosPerDay: 20 * usd, StartDay: "2026-11-27", EndDay: end}
	if applied, err := f.applyOverride(o); err != nil || !applied {
		t.Fatalf("apply: %v %v", applied, err)
	}
	if b := f.quotaBalance("2026-11-27"); *b.LimitMicros != 45*usd {
		t.Fatalf("today's limit after the raise = %d", *b.LimitMicros)
	}
	st, err := f.l.TodayQuota(f.ctx, "alice")
	if err != nil || st.LimitMicros != 45*usd || st.ExtraMicros != 20*usd || len(st.Overrides) != 1 || st.Overrides[0].EndDay != "2026-11-29" {
		t.Fatalf("today's quota = %+v err %v", st, err)
	}
	// 同一申请重复生效只算一次。
	o.ID = "qo-dup"
	if applied, err := f.applyOverride(o); err != nil || applied {
		t.Fatalf("second apply = %v %v, want a no-op", applied, err)
	}
	if n := f.count(`SELECT count(*) FROM quota_overrides`); n != 1 {
		t.Fatalf("overrides = %d", n)
	}
	for i, want := range []int64{45 * usd, 45 * usd, 25 * usd} {
		f.clock.Advance(24 * time.Hour)
		id := fmt.Sprintf("r-day%d", i+2)
		a := f.mustAdmit(id, cheapCand(100))
		if got := *a.Accounts[0].LimitMicros; got != want {
			t.Errorf("day %s limit = %d, want %d", a.QuotaDay, got, want)
		}
	}
	f.verifyClean()
}

// 基础额度当天被调低（改配置后重启）时，提额只在当天账户的原上限上累加，不按新的基础额度重算：
// 重算会让上限低于已用金额、违反账户的 CHECK，审批的最后一级因此无法完成（评审 #7）。
func TestQuotaOverrideAddsToTheExistingLimit(t *testing.T) {
	f := quotaFixture(t, 25*usd, shanghai)
	f.spend("r-used", 20*usd)
	f.l = f.l.WithQuota(QuotaConfig{DailyBaseMicros: 10 * usd, MaxExtraPerDayMicros: 200 * usd, Location: shanghai})
	f.approvalRequest("ar-1")
	o := QuotaOverride{ID: "qo-1", PrincipalID: "alice", ApprovalRequestID: "ar-1", ExtraMicrosPerDay: 5 * usd, StartDay: "2026-11-27", EndDay: "2026-11-27"}
	if applied, err := f.applyOverride(o); err != nil || !applied {
		t.Fatalf("apply after lowering the base: %v %v", applied, err)
	}
	if b := f.quotaBalance("2026-11-27"); *b.LimitMicros != 30*usd || b.SettledMicros != 20*usd {
		t.Fatalf("today's account after the raise = %+v, want the original $25 plus $5", b)
	}
	// 第二天新建的账户按新的基础额度计算，这次提额只覆盖到今天。
	f.clock.Advance(24 * time.Hour)
	a := f.mustAdmit("r-next", cheapCand(100))
	if got := *a.Accounts[0].LimitMicros; got != 10*usd {
		t.Fatalf("next day's limit = %d, want the new $10 base", got)
	}
	f.verifyClean()
}

func TestQuotaOverrideRespectsTheDailyMaximum(t *testing.T) {
	f := quotaFixture(t, 25*usd, time.UTC)
	f.approvalRequest("ar-1")
	f.approvalRequest("ar-2")
	if _, err := f.applyOverride(QuotaOverride{ID: "qo-1", PrincipalID: "alice", ApprovalRequestID: "ar-1", ExtraMicrosPerDay: 150 * usd,
		StartDay: "2026-11-28", EndDay: "2026-11-30"}); err != nil {
		t.Fatal(err)
	}
	// 与第一条在 11-30 重叠：150 + 60 > 200。
	_, err := f.applyOverride(QuotaOverride{ID: "qo-2", PrincipalID: "alice", ApprovalRequestID: "ar-2", ExtraMicrosPerDay: 60 * usd,
		StartDay: "2026-11-30", EndDay: "2026-12-02"})
	if !errors.Is(err, ErrQuotaExtraLimit) {
		t.Fatalf("err = %v, want ErrQuotaExtraLimit", err)
	}
	if n := f.count(`SELECT count(*) FROM quota_overrides`); n != 1 {
		t.Fatalf("overrides after a refused raise = %d", n)
	}
	if peak, err := f.l.PeakExtra(f.ctx, "alice", "2026-11-25", "2026-12-05"); err != nil || peak != 150*usd {
		t.Fatalf("peak = %d err %v", peak, err)
	}
	// 不重叠的提额可以叠加到上限。
	if _, err := f.applyOverride(QuotaOverride{ID: "qo-3", PrincipalID: "alice", ApprovalRequestID: "ar-2", ExtraMicrosPerDay: 200 * usd,
		StartDay: "2026-12-01", EndDay: "2026-12-02"}); err != nil {
		t.Fatalf("non-overlapping raise: %v", err)
	}
}

func TestQuotaDayFollowsTheEnterpriseTimezone(t *testing.T) {
	f := newFixture(t, 1)
	at := time.Date(2026, 11, 27, 17, 30, 0, 0, time.UTC)
	if d := f.l.WithQuota(QuotaConfig{DailyBaseMicros: 1, Location: time.UTC}).QuotaDay(at); d != "2026-11-27" {
		t.Errorf("UTC day = %s", d)
	}
	if d := f.l.WithQuota(QuotaConfig{DailyBaseMicros: 1, Location: shanghai}).QuotaDay(at); d != "2026-11-28" {
		t.Errorf("Shanghai day = %s", d)
	}
	reset, err := f.l.WithQuota(QuotaConfig{DailyBaseMicros: 1, Location: shanghai}).ResetAt("2026-11-28")
	if err != nil || !reset.Equal(time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)) {
		t.Errorf("reset = %s err %v", reset, err)
	}
}

func TestAdmissionRequiresAnActiveOwnerWithADepartment(t *testing.T) {
	f := quotaFixture(t, 25*usd, time.UTC)
	// v0.2 遗留：授权所属人员不属于部门（没有每日额度可以约束），拒绝且不写任何行。
	f.exec(`UPDATE principals SET department_id = NULL WHERE id = 'alice'`)
	if _, err := f.admit("r1", "cheap", cheapCand(100)); !errors.Is(err, ErrNoDepartment) {
		t.Fatalf("err = %v, want ErrNoDepartment", err)
	}
	if f.count(`SELECT count(*) FROM reservations`)+f.count(`SELECT count(*) FROM budget_accounts WHERE owner_kind = 'quota'`) != 0 {
		t.Fatal("a refused admission wrote rows")
	}
	if _, err := f.l.PathRemaining(f.ctx, "g-1"); !errors.Is(err, ErrNoDepartment) {
		t.Fatalf("path remaining err = %v", err)
	}
	f.exec(`UPDATE principals SET department_id = 'platform', ai_suspended = 1, suspended_at = 1, suspended_by = 'olivia' WHERE id = 'alice'`)
	if _, err := f.admit("r2", "cheap", cheapCand(100)); !errors.Is(err, ErrPrincipalInactive) {
		t.Fatalf("suspended owner: err = %v", err)
	}
	f.exec(`UPDATE principals SET ai_suspended = 0, suspended_at = NULL, suspended_by = NULL, active = 0 WHERE id = 'alice'`)
	if _, err := f.admit("r3", "cheap", cheapCand(100)); !errors.Is(err, ErrPrincipalInactive) {
		t.Fatalf("inactive owner: err = %v", err)
	}
}

func TestPathRemainingReportsTheTightestAccount(t *testing.T) {
	f := newFixture(t, 10*usd) // 授权账户 $10，额度 $25
	pb, err := f.l.PathRemaining(f.ctx, "g-1")
	if err != nil || pb.Kind != AccountGrant || pb.RemainingMicros != 10*usd {
		t.Fatalf("before any request: %+v err %v", pb, err)
	}
	f.exec(`UPDATE budget_accounts SET limit_micros = NULL WHERE id = 'grant:g-1'`)
	pb, err = f.l.PathRemaining(f.ctx, "g-1")
	if err != nil || pb.Kind != AccountQuota || pb.RemainingMicros != 25*usd || pb.QuotaDay != "2026-11-27" || pb.ResetAt.IsZero() {
		t.Fatalf("quota without an account yet: %+v err %v", pb, err)
	}
	f.spend("r1", 5*usd)
	f.exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, settled_micros, created_at, updated_at)
		VALUES ('dept:platform', 'department', 'platform', 100000000, 0, 0, 0)`)
	pb, _ = f.l.PathRemaining(f.ctx, "g-1")
	if pb.Kind != AccountQuota || pb.RemainingMicros != 20*usd || pb.SettledMicros != 5*usd {
		t.Fatalf("after spending: %+v", pb)
	}
	f.exec(`UPDATE budget_accounts SET limit_micros = 1000 WHERE id = 'dept:platform'`)
	if pb, _ = f.l.PathRemaining(f.ctx, "g-1"); pb.Kind != AccountDepartment || pb.RemainingMicros != 1000 {
		t.Fatalf("department is the tightest: %+v", pb)
	}
}

func (f *fixture) addGrantFor(grantID, principal string) {
	f.t.Helper()
	now := store.Millis(f.clock.Now())
	exp := store.Millis(f.clock.Now().Add(365 * 24 * time.Hour))
	f.exec(`INSERT INTO grants (id, kind, principal_id, department_id, models_json, budget_policy, status, expires_at, vk_name, vk_id, key_prefix, key_sha256, created_at, updated_at)
		VALUES (?, 'default', ?, 'platform', '["mockllm/cheap-mini"]', 'downgrade', 'active', ?, ?, ?, 'sk-bf-xx', ?, ?, ?)`,
		grantID, principal, exp, "jev-grant-"+grantID, "vk-"+grantID, "sha-"+grantID, now, now)
	f.exec(`INSERT INTO budget_accounts (id, owner_kind, owner_id, limit_micros, created_at, updated_at) VALUES (?, 'grant', ?, NULL, ?, ?)`,
		"grant:"+grantID, grantID, now, now)
}

func (f *fixture) spendAs(grantID, resID string, cost int64) {
	f.t.Helper()
	if _, err := f.l.Admit(f.ctx, AdmitRequest{ReservationID: resID, GrantID: grantID, Candidates: []Candidate{strongCand(cost)},
		DesiredTier: "strong", PromptTokensEst: 0, MaxOutputTokens: 100, TailAllowanceTokens: 0}); err != nil {
		f.t.Fatalf("admit %s: %v", resID, err)
	}
	f.register(resID, 0, "mockllm/strong-pro")
	f.finalize(resID, reported(0, 0, cost/20))
}

// 两个团队、三个成员、14 天：按额度账户上的团队快照汇总，没有数据的日子为 0 用量与应有上限。
func TestTeamUsageByDay(t *testing.T) {
	f := quotaFixture(t, 25*usd, time.UTC)
	if _, err := f.st.SyncDirectory(f.ctx, []store.Department{{ID: "platform"}, {ID: "research"}},
		[]store.Team{{ID: "infra", DepartmentID: "platform", Name: "基础设施组"}, {ID: "web", DepartmentID: "platform", Name: "前端组"},
			{ID: "nlp", DepartmentID: "research"}},
		[]store.Principal{{ID: "alice", Name: "Alice", Role: "employee", DepartmentID: "platform", TeamID: "infra"},
			{ID: "devin", Name: "Devin", Role: "developer", DepartmentID: "platform", TeamID: "infra"},
			{ID: "amy", Name: "Amy", Role: "employee", DepartmentID: "platform", TeamID: "web"},
			{ID: "carol", Role: "employee", DepartmentID: "research", TeamID: "nlp"},
			{ID: "olivia", Role: "ai_admin"}}); err != nil {
		t.Fatal(err)
	}
	f.addGrantFor("g-devin", "devin")
	f.addGrantFor("g-amy", "amy")
	from := "2026-11-27"
	f.spendAs("g-1", "a1", 2*usd) // alice 第 1 天
	f.spendAs("g-amy", "m1", 1*usd)
	f.clock.Advance(3 * 24 * time.Hour) // 第 4 天
	f.spendAs("g-1", "a4", 3*usd)
	f.spendAs("g-devin", "d4", 4*usd)
	f.clock.Advance(10 * 24 * time.Hour) // 第 14 天
	f.spendAs("g-amy", "m14", 5*usd)
	to := f.l.Today()
	if to != "2026-12-10" {
		t.Fatalf("today = %s", to)
	}
	got, err := f.l.TeamUsageByDay(f.ctx, UsageScope{DepartmentID: "platform"}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].TeamID != "infra" || got[1].TeamID != "web" || got[0].TeamName != "基础设施组" {
		t.Fatalf("teams = %+v", got)
	}
	infra, web := got[0], got[1]
	if len(infra.Days) != 14 || len(infra.Members) != 2 || infra.Members[0].PrincipalID != "alice" || infra.Members[1].PrincipalID != "devin" ||
		infra.Members[0].Name != "Alice" {
		t.Fatalf("infra = %+v", infra)
	}
	day := func(tu TeamUsage, i int) DayUsage { return tu.Days[i] }
	if d := day(infra, 0); d.SettledMicros != 2*usd || d.LimitMicros != 50*usd {
		t.Errorf("infra day 1 = %+v", d)
	}
	if d := day(infra, 3); d.SettledMicros != 7*usd || d.LimitMicros != 50*usd {
		t.Errorf("infra day 4 = %+v", d)
	}
	if d := day(infra, 1); d.SettledMicros != 0 || d.LimitMicros != 50*usd {
		t.Errorf("infra day 2 (no data) = %+v", d)
	}
	if d := infra.Members[1].Days[0]; d.SettledMicros != 0 || d.LimitMicros != 25*usd {
		t.Errorf("devin day 1 (no account) = %+v", d)
	}
	if d := day(web, 13); d.SettledMicros != 5*usd || len(web.Members) != 1 {
		t.Errorf("web day 14 = %+v members %d", d, len(web.Members))
	}
	// 团队范围只返回那个团队；研究部看不到平台部的数据。
	only, err := f.l.TeamUsageByDay(f.ctx, UsageScope{TeamID: "web"}, from, to)
	if err != nil || len(only) != 1 || only[0].TeamID != "web" {
		t.Fatalf("team scope = %+v err %v", only, err)
	}
	research, err := f.l.TeamUsageByDay(f.ctx, UsageScope{DepartmentID: "research"}, from, to)
	if err != nil || len(research) != 1 || research[0].TeamID != "nlp" || research[0].Days[3].SettledMicros != 0 {
		t.Fatalf("research scope = %+v err %v", research, err)
	}
	all, err := f.l.TeamUsageByDay(f.ctx, UsageScope{All: true}, from, to)
	if err != nil || len(all) != 3 {
		t.Fatalf("all teams = %d err %v", len(all), err)
	}
	// 个人的按天用量。
	mine, err := f.l.DailyUsage(f.ctx, "alice", from, to)
	if err != nil || len(mine) != 14 || mine[0].SettledMicros != 2*usd || mine[3].SettledMicros != 3*usd || mine[5].LimitMicros != 25*usd {
		t.Fatalf("alice daily = %+v err %v", mine, err)
	}
	if _, err := f.l.DailyUsage(f.ctx, "alice", to, from); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("reversed range err = %v", err)
	}
	f.verifyClean()
}
