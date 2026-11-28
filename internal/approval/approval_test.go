package approval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"jevrouting/internal/ledger"
	"jevrouting/internal/store"
)

const usd = 1_000_000

var models = map[string]bool{"mockllm/cheap-mini": true, "mockllm/std-plus": true}

type fixture struct {
	t   *testing.T
	ctx context.Context
	st  *store.Store
	led *ledger.Ledger
	e   *Engine
	now time.Time
}

// 测试组织：平台部（infra 团队：alice、erin=团队负责人、devin；web 团队：amy，没有团队负责人；部门负责人 bob），
// 研究部（nlp 团队：carol、hank=团队负责人；部门负责人 dan），企业管理层 grace，AI 管理员 olivia。
var people = []store.Principal{
	{ID: "alice", Name: "Alice", Role: "employee", DepartmentID: "platform", TeamID: "infra"},
	{ID: "erin", Name: "Erin", Role: "team_lead", DepartmentID: "platform", TeamID: "infra"},
	{ID: "devin", Name: "Devin", Role: "developer", DepartmentID: "platform", TeamID: "infra"},
	{ID: "amy", Name: "Amy", Role: "employee", DepartmentID: "platform", TeamID: "web"},
	{ID: "bob", Name: "Bob", Role: "dept_head", DepartmentID: "platform"},
	{ID: "carol", Name: "Carol", Role: "employee", DepartmentID: "research", TeamID: "nlp"},
	{ID: "hank", Name: "Hank", Role: "team_lead", DepartmentID: "research", TeamID: "nlp"},
	{ID: "dan", Name: "Dan", Role: "dept_head", DepartmentID: "research"},
	{ID: "grace", Name: "Grace", Role: "executive"},
	{ID: "olivia", Name: "Olivia", Role: "ai_admin"},
}

func newFixture(t *testing.T, extra ...store.Principal) *fixture {
	t.Helper()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fixture{t: t, ctx: context.Background(), st: st, now: now}
	f.sync(append(append([]store.Principal(nil), people...), extra...)...)
	f.led = ledger.New(st, clock).WithQuota(ledger.QuotaConfig{DailyBaseMicros: 25 * usd, MaxExtraPerDayMicros: 200 * usd, Location: time.UTC})
	f.e = New(st, f.led, Config{
		QuotaLevels: func(amount int64) int {
			switch {
			case amount <= 100*usd:
				return 1
			case amount <= 500*usd:
				return 2
			}
			return 3
		},
		NewKeyLevels: 1, MaxPending: 5, MaxRaiseDays: 30, MaxExtraPerDayMicros: 200 * usd, MaxKeyValidityDays: 30,
		ModelEnabled: func(id string) bool { return models[id] },
	})
	return f
}

func (f *fixture) sync(ps ...store.Principal) {
	f.t.Helper()
	if _, err := f.st.SyncDirectory(f.ctx, []store.Department{{ID: "platform"}, {ID: "research"}},
		[]store.Team{{ID: "infra", DepartmentID: "platform"}, {ID: "web", DepartmentID: "platform"}, {ID: "nlp", DepartmentID: "research"}}, ps); err != nil {
		f.t.Fatal(err)
	}
}

func actor(id string) Actor {
	for _, p := range people {
		if p.ID == id {
			return Actor{ID: p.ID, Role: p.Role, DepartmentID: p.DepartmentID, TeamID: p.TeamID}
		}
	}
	panic("unknown person " + id)
}

func raise(extraUSD int64, days int) Submission {
	b, _ := json.Marshal(QuotaIncrease{ExtraMicrosPerDay: extraUSD * usd, Days: days})
	return Submission{Kind: KindQuotaIncrease, Payload: b, Reason: "本周要跑一批评测"}
}

func (f *fixture) submit(who string, s Submission) *Request {
	f.t.Helper()
	r, err := f.e.Submit(f.ctx, actor(who), s)
	if err != nil {
		f.t.Fatalf("submit as %s: %v", who, err)
	}
	return r
}

func (f *fixture) decide(who, id, decision, comment string) (*DecideResult, error) {
	return f.e.Decide(f.ctx, actor(who), id, decision, comment, nil)
}

func levels(steps []StepState) string {
	var out []string
	for _, s := range steps {
		out = append(out, fmt.Sprintf("L%d:%s:%s", s.Level, s.ScopeKind, s.ScopeID))
	}
	return strings.Join(out, " ")
}

// 审批链解析（计划 003 的 High-Level Technical Design 中的表格）。
func TestChainResolution(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		who    string
		levels int
		want   string
	}{
		{"alice", 1, "L1:team:infra"},
		{"alice", 2, "L1:team:infra L2:department:platform"},
		{"alice", 3, "L1:team:infra L2:department:platform L3:enterprise:"},
		{"erin", 1, "L2:department:platform"}, // 团队负责人自己的一级申请交给部门负责人（AE4）
		{"erin", 2, "L2:department:platform"},
		{"bob", 1, "L3:enterprise:"}, // 部门负责人自己的申请交给企业管理层（AE4）
		{"bob", 2, "L3:enterprise:"},
		{"amy", 1, "L2:department:platform"}, // 团队没有负责人：一级上移
		{"carol", 2, "L1:team:nlp L2:department:research"},
	}
	for _, c := range cases {
		a := actor(c.who)
		steps, err := resolveChain(f.ctx, f.st.R, requester{ID: a.ID, DepartmentID: a.DepartmentID, TeamID: a.TeamID}, c.levels)
		if err != nil {
			t.Fatalf("%s/%d: %v", c.who, c.levels, err)
		}
		var ss []StepState
		for _, s := range steps {
			ss = append(ss, StepState{Step: s})
		}
		if got := levels(ss); got != c.want {
			t.Errorf("%s needing %d level(s): %s, want %s", c.who, c.levels, got, c.want)
		}
	}
	// 没有企业管理层时，部门负责人的申请三级都没有可用审批人：拒绝提交。
	var noExec []store.Principal
	for _, p := range people {
		if p.Role != "executive" {
			noExec = append(noExec, p)
		}
	}
	f.sync(noExec...)
	if _, err := f.e.Submit(f.ctx, actor("bob"), raise(10, 1)); !errors.Is(err, ErrNoApprover) {
		t.Fatalf("submit without any approver: %v", err)
	}
}

// AE2：每天 +$20、3 天（$60，一级）；团队负责人通过后立即生效，今天额度 $45。
func TestOneLevelRaiseAppliesOnApproval(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(20, 3))
	if r.Status != StatusPending || r.TotalSteps != 1 || r.AmountMicros != 60*usd || levels(r.Steps) != "L1:team:infra" || r.RequesterName != "Alice" {
		t.Fatalf("submitted = %+v", r)
	}
	pending, err := f.e.ListPending(f.ctx, actor("erin"), 0)
	if err != nil || len(pending) != 1 || pending[0].ID != r.ID {
		t.Fatalf("erin's queue = %v err %v", pending, err)
	}
	if q, _ := f.e.ListPending(f.ctx, actor("bob"), 0); len(q) != 0 {
		t.Fatalf("bob must not see a one-level request: %v", q)
	}
	res, err := f.decide("erin", r.ID, DecisionApprove, "")
	if err != nil || res.Request.Status != StatusApproved || res.Request.DecidedAt == nil || res.IssueGrantID != "" {
		t.Fatalf("approve = %+v err %v", res, err)
	}
	st, err := f.led.TodayQuota(f.ctx, "alice")
	if err != nil || st.LimitMicros != 45*usd || len(st.Overrides) != 1 || st.Overrides[0].EndDay != "2026-11-29" {
		t.Fatalf("quota after approval = %+v err %v", st, err)
	}
	var result map[string]any
	if err := json.Unmarshal(res.Request.Result, &result); err != nil || result["end_day"] != "2026-11-29" {
		t.Fatalf("result = %s", res.Request.Result)
	}
	for _, action := range []string{"approval.submit", "approval.approve", "approval.apply"} {
		var n int
		f.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE object_id = ? AND action = ?`, r.ID, action).Scan(&n)
		if n != 1 {
			t.Errorf("%s audits = %d", action, n)
		}
	}
	if hist, _ := f.e.ListDecidedBy(f.ctx, actor("erin"), 0); len(hist) != 1 {
		t.Fatalf("erin's history = %v", hist)
	}
}

// AE3：每天 +$50、6 天（$300，两级）；一级通过后流转到部门负责人，部门负责人驳回必须写原因。
func TestTwoLevelRaiseCanBeRejectedAtTheSecondLevel(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(50, 6))
	if r.TotalSteps != 2 {
		t.Fatalf("steps = %d", r.TotalSteps)
	}
	// 还没轮到部门负责人。
	if _, err := f.decide("bob", r.ID, DecisionApprove, ""); !errors.Is(err, ErrNotYourTurn) {
		t.Fatalf("bob before erin: %v", err)
	}
	if res, err := f.decide("erin", r.ID, DecisionApprove, "同意"); err != nil || res.Request.CurrentStep != 1 || res.Request.Status != StatusPending {
		t.Fatalf("first level = %+v err %v", res, err)
	}
	if q, _ := f.e.ListPending(f.ctx, actor("bob"), 0); len(q) != 1 {
		t.Fatalf("bob's queue after the first level = %d", len(q))
	}
	if _, err := f.decide("bob", r.ID, DecisionReject, "  "); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("reject without a reason: %v", err)
	}
	res, err := f.decide("bob", r.ID, DecisionReject, "本月部门预算紧张")
	if err != nil || res.Request.Status != StatusRejected {
		t.Fatalf("reject = %+v err %v", res, err)
	}
	s := res.Request.Steps
	if s[0].Decision != DecisionApprove || s[0].DecidedBy != "erin" || s[1].Decision != DecisionReject || s[1].Comment != "本月部门预算紧张" {
		t.Fatalf("steps = %+v", s)
	}
	if st, _ := f.led.TodayQuota(f.ctx, "alice"); st.LimitMicros != 25*usd {
		t.Fatalf("a rejected raise must not change the quota: %+v", st)
	}
}

// 三级审批（总额超过 $500）：团队负责人、部门负责人、企业管理层依次通过后才生效；
// 部门负责人自己的申请只有企业管理层一级（评审 #4）。
func TestThreeLevelRaiseNeedsTheExecutive(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(200, 3))
	if r.TotalSteps != 3 || levels(r.Steps) != "L1:team:infra L2:department:platform L3:enterprise:" {
		t.Fatalf("submitted = %+v (%s)", r, levels(r.Steps))
	}
	if _, err := f.decide("grace", r.ID, DecisionApprove, ""); !errors.Is(err, ErrNotYourTurn) {
		t.Fatalf("grace before the first two levels: %v", err)
	}
	for i, who := range []string{"erin", "bob"} {
		res, err := f.decide(who, r.ID, DecisionApprove, "同意")
		if err != nil || res.Request.Status != StatusPending || res.Request.CurrentStep != i+1 {
			t.Fatalf("%s's approval = %+v err %v", who, res, err)
		}
	}
	if st, _ := f.led.TodayQuota(f.ctx, "alice"); st.LimitMicros != 25*usd {
		t.Fatalf("the raise must wait for the executive: %+v", st)
	}
	q, err := f.e.ListPending(f.ctx, actor("grace"), 0)
	if err != nil || len(q) != 1 || q[0].ID != r.ID {
		t.Fatalf("grace's queue = %v err %v", q, err)
	}
	res, err := f.decide("grace", r.ID, DecisionApprove, "")
	if err != nil || res.Request.Status != StatusApproved {
		t.Fatalf("grace's approval = %+v err %v", res, err)
	}
	if st, _ := f.led.TodayQuota(f.ctx, "alice"); st.LimitMicros != 225*usd {
		t.Fatalf("quota after the third level = %+v", st)
	}
	own := f.submit("bob", raise(10, 1))
	if own.TotalSteps != 1 || levels(own.Steps) != "L3:enterprise:" {
		t.Fatalf("bob's own request = %s", levels(own.Steps))
	}
	if _, err := f.decide("bob", own.ID, DecisionApprove, ""); err == nil {
		t.Fatal("nobody may decide their own request")
	}
	if res, err := f.decide("grace", own.ID, DecisionApprove, ""); err != nil || res.Request.Status != StatusApproved {
		t.Fatalf("grace approving bob's request = %+v err %v", res, err)
	}
	if st, _ := f.led.TodayQuota(f.ctx, "bob"); st.LimitMicros != 35*usd {
		t.Fatalf("bob's quota after approval = %+v", st)
	}
}

// 两个提交时各自合法的提额先后通过：后一个在最后一级生效时撞上“每日增加额合计上限”，
// 整个决定回滚，申请仍在审批中、没有第二条覆盖记录，且仍可被驳回（KTD4，评审 #5）。
func TestApplyTimeExtraLimitRollsBackTheDecision(t *testing.T) {
	f := newFixture(t)
	first := f.submit("alice", raise(150, 1))
	second := f.submit("alice", raise(60, 1))
	for _, who := range []string{"erin", "bob"} {
		if _, err := f.decide(who, first.ID, DecisionApprove, ""); err != nil {
			t.Fatalf("%s approving the first raise: %v", who, err)
		}
	}
	if _, err := f.decide("erin", second.ID, DecisionApprove, ""); !errors.Is(err, ErrQuotaExtraLimit) {
		t.Fatalf("approving the second raise: %v, want ErrQuotaExtraLimit", err)
	}
	got := mustGet(f, second.ID)
	if got.Status != StatusPending || got.CurrentStep != 0 || got.Steps[0].Decision != "" {
		t.Fatalf("second raise after the refused apply = %+v", got)
	}
	var n int
	f.st.R.QueryRow(`SELECT count(*) FROM quota_overrides`).Scan(&n)
	if n != 1 {
		t.Fatalf("overrides = %d, want only the first raise", n)
	}
	if st, _ := f.led.TodayQuota(f.ctx, "alice"); st.LimitMicros != 175*usd {
		t.Fatalf("quota = %+v, want $25 + $150", st)
	}
	if res, err := f.decide("erin", second.ID, DecisionReject, "当天的提额已到上限"); err != nil || res.Request.Status != StatusRejected {
		t.Fatalf("rejecting the second raise = %+v err %v", res, err)
	}
}

// AE5：两个一级审批人同时通过同一个申请，或同一个人双击：只记一次决定，其余返回冲突。
func TestConcurrentDecisionsTakeEffectOnce(t *testing.T) {
	eve := store.Principal{ID: "eve", Name: "Eve", Role: "team_lead", DepartmentID: "platform", TeamID: "infra"}
	f := newFixture(t, eve)
	people = append(people, eve)
	t.Cleanup(func() { people = people[:len(people)-1] })
	r := f.submit("alice", raise(10, 2))
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, conflict := 0, 0
	for _, who := range []string{"erin", "eve", "erin", "eve", "erin"} {
		wg.Add(1)
		go func(who string) {
			defer wg.Done()
			_, err := f.decide(who, r.ID, DecisionApprove, "")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrConflict):
				conflict++
			default:
				t.Errorf("%s: %v", who, err)
			}
		}(who)
	}
	wg.Wait()
	if ok != 1 || conflict != 4 {
		t.Fatalf("ok %d conflict %d, want 1/4", ok, conflict)
	}
	var overrides int
	f.st.R.QueryRow(`SELECT count(*) FROM quota_overrides WHERE approval_request_id = ?`, r.ID).Scan(&overrides)
	if overrides != 1 {
		t.Fatalf("overrides = %d", overrides)
	}
	// 页面停在旧步骤时提交：期望步骤不匹配也是冲突。
	r2 := f.submit("alice", raise(50, 6))
	f.decide("erin", r2.ID, DecisionApprove, "")
	zero := 0
	if _, err := f.e.Decide(f.ctx, actor("bob"), r2.ID, DecisionApprove, "", &zero); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale expected step: %v", err)
	}
}

func TestDecisionsAreLimitedToTheRightPeople(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(10, 1))
	if _, err := f.decide("hank", r.ID, DecisionApprove, ""); !errors.Is(err, ErrNotDecider) {
		t.Fatalf("another team's lead: %v", err)
	}
	if _, err := f.decide("dan", r.ID, DecisionApprove, ""); !errors.Is(err, ErrNotDecider) {
		t.Fatalf("another department's head: %v", err)
	}
	if _, err := f.decide("devin", r.ID, DecisionApprove, ""); !errors.Is(err, ErrNotDecider) {
		t.Fatalf("a developer: %v", err)
	}
	er := f.submit("erin", raise(10, 1)) // 交给 bob
	if _, err := f.decide("erin", er.ID, DecisionApprove, ""); !errors.Is(err, ErrSelfDecision) {
		t.Fatalf("self decision: %v", err)
	}
	if _, err := f.decide("bob", er.ID, DecisionApprove, ""); err != nil {
		t.Fatalf("bob deciding erin's request: %v", err)
	}
	if _, err := f.e.Decide(f.ctx, actor("bob"), "nope", DecisionApprove, "", nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown request: %v", err)
	}
	if !CanView(actor("bob"), mustGet(f, er.ID)) || CanView(actor("hank"), mustGet(f, r.ID)) || !CanView(actor("alice"), mustGet(f, r.ID)) {
		t.Fatal("CanView rules")
	}
}

func mustGet(f *fixture, id string) *Request {
	f.t.Helper()
	r, err := f.e.Get(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// 生效失败（注入执行器错误）时整个决定回滚：申请停在最后一步，没有覆盖记录也没有新 Key。
func TestFailedApplyRollsBackTheDecision(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(10, 1))
	applyHook = func(string) error { return errors.New("injected") }
	t.Cleanup(func() { applyHook = nil })
	if _, err := f.decide("erin", r.ID, DecisionApprove, ""); err == nil {
		t.Fatal("the decision must fail when applying fails")
	}
	got := mustGet(f, r.ID)
	if got.Status != StatusPending || got.CurrentStep != 0 || got.Steps[0].Decision != "" {
		t.Fatalf("request after a failed apply = %+v", got)
	}
	var n int
	f.st.R.QueryRow(`SELECT count(*) FROM quota_overrides`).Scan(&n)
	if n != 0 {
		t.Fatal("a failed apply left an override")
	}
	applyHook = nil
	if _, err := f.decide("erin", r.ID, DecisionApprove, ""); err != nil {
		t.Fatalf("retry after the failure: %v", err)
	}
}

func TestApprovedNewKeyIsQueuedForIssue(t *testing.T) {
	f := newFixture(t)
	payload, _ := json.Marshal(NewKey{Models: []string{"mockllm/cheap-mini"}, ValidityDays: 7, Purpose: "接入内部问答机器人"})
	r := f.submit("alice", Submission{Kind: KindNewKey, Payload: payload, Reason: "新项目"})
	if r.TotalSteps != 1 || r.AmountMicros != 0 {
		t.Fatalf("new key request = %+v", r)
	}
	res, err := f.decide("erin", r.ID, DecisionApprove, "")
	if err != nil || res.IssueGrantID == "" {
		t.Fatalf("approve = %+v err %v", res, err)
	}
	g, err := f.st.GrantByID(f.ctx, res.IssueGrantID)
	if err != nil || g.Kind != "applied" || g.ApprovalRequestID != r.ID || g.Status != "issuing" || g.PrincipalID != "alice" || g.BudgetPolicy != "downgrade" {
		t.Fatalf("grant = %+v err %v", g, err)
	}
	if !g.ExpiresAt.Equal(f.now.Add(7 * 24 * time.Hour)) {
		t.Fatalf("expires at %s", g.ExpiresAt)
	}
	var tasks, unlimited int
	f.st.R.QueryRow(`SELECT count(*) FROM outbox WHERE grant_id = ? AND kind = 'issue_vk' AND status = 'pending'`, g.ID).Scan(&tasks)
	f.st.R.QueryRow(`SELECT count(*) FROM budget_accounts WHERE id = ? AND limit_micros IS NULL`, "grant:"+g.ID).Scan(&unlimited)
	if tasks != 1 || unlimited != 1 {
		t.Fatalf("issue tasks %d, unlimited account %d", tasks, unlimited)
	}
}

func TestCancelOnlyOwnPendingRequests(t *testing.T) {
	f := newFixture(t)
	r := f.submit("alice", raise(10, 1))
	if _, err := f.e.Cancel(f.ctx, actor("erin"), r.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("someone else cancelling: %v", err)
	}
	got, err := f.e.Cancel(f.ctx, actor("alice"), r.ID)
	if err != nil || got.Status != StatusCancelled {
		t.Fatalf("cancel = %+v err %v", got, err)
	}
	if _, err := f.e.Cancel(f.ctx, actor("alice"), r.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("second cancel: %v", err)
	}
	if _, err := f.decide("erin", r.ID, DecisionApprove, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("deciding a cancelled request: %v", err)
	}
	done := f.submit("alice", raise(10, 1))
	f.decide("erin", done.ID, DecisionApprove, "")
	if _, err := f.e.Cancel(f.ctx, actor("alice"), done.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancelling an approved request: %v", err)
	}
	mine, err := f.e.ListMine(f.ctx, "alice", "", 0)
	if err != nil || len(mine) != 2 {
		t.Fatalf("alice's requests = %d err %v", len(mine), err)
	}
}

func TestSubmissionLimitsAndValidation(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 5; i++ {
		f.submit("alice", raise(1, 1))
	}
	if _, err := f.e.Submit(f.ctx, actor("alice"), raise(1, 1)); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("sixth pending request: %v", err)
	}
	bad := map[string]Submission{
		"unknown kind":      {Kind: "salary", Payload: json.RawMessage(`{}`), Reason: "x"},
		"unknown field":     {Kind: KindQuotaIncrease, Payload: json.RawMessage(`{"extra_micros_per_day":1,"days":1,"bonus":1}`), Reason: "x"},
		"zero days":         raise(10, 0),
		"too many days":     raise(10, 31),
		"zero extra":        raise(0, 1),
		"extra over max":    raise(201, 1),
		"trailing data":     {Kind: KindQuotaIncrease, Payload: json.RawMessage(`{"extra_micros_per_day":1,"days":1} {}`), Reason: "x"},
		"empty reason":      {Kind: KindQuotaIncrease, Payload: json.RawMessage(`{"extra_micros_per_day":1,"days":1}`), Reason: " "},
		"unknown model":     {Kind: KindNewKey, Payload: json.RawMessage(`{"models":["x/y"],"validity_days":1,"purpose":"p"}`), Reason: "x"},
		"no models":         {Kind: KindNewKey, Payload: json.RawMessage(`{"models":[],"validity_days":1,"purpose":"p"}`), Reason: "x"},
		"validity too long": {Kind: KindNewKey, Payload: json.RawMessage(`{"models":["mockllm/cheap-mini"],"validity_days":31,"purpose":"p"}`), Reason: "x"},
		"no purpose":        {Kind: KindNewKey, Payload: json.RawMessage(`{"models":["mockllm/cheap-mini"],"validity_days":1}`), Reason: "x"},
		"strategy override outside dev mode": {Kind: KindNewKey,
			Payload: json.RawMessage(`{"models":["mockllm/cheap-mini"],"validity_days":1,"purpose":"p","allow_strategy_override":true}`), Reason: "x"},
	}
	for name, s := range bad {
		if _, err := f.e.Submit(f.ctx, actor("carol"), s); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := f.e.Submit(f.ctx, actor("grace"), raise(1, 1)); !errors.Is(err, ErrNotAIUser) {
		t.Fatalf("executive submitting: %v", err)
	}
	if _, err := f.st.W.Exec(`UPDATE principals SET ai_suspended = 1, suspended_at = 1, suspended_by = 'olivia' WHERE id = 'carol'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Submit(f.ctx, actor("carol"), raise(1, 1)); !errors.Is(err, ErrNotAIUser) {
		t.Fatalf("suspended principal submitting: %v", err)
	}
	// 单日增加额合计上限在提交时就校验：已有每天 +$150，再申请每天 +$60 被拒。
	big := f.submit("amy", raise(150, 2)) // $300 → 两级，amy 的一级上移到 bob，去重后一步
	if big.TotalSteps != 1 || levels(big.Steps) != "L2:department:platform" {
		t.Fatalf("amy's raise = %s", levels(big.Steps))
	}
	if _, err := f.decide("bob", big.ID, DecisionApprove, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.Submit(f.ctx, actor("amy"), raise(60, 1)); !errors.Is(err, ErrQuotaExtraLimit) {
		t.Fatalf("raise over the daily maximum: %v", err)
	}
}
