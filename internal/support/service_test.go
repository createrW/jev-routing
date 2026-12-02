package support

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"jevrouting/internal/approval"
	"jevrouting/internal/explain"
	"jevrouting/internal/ledger"
	"jevrouting/internal/models"
	"jevrouting/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	t     *testing.T
	ctx   context.Context
	st    *store.Store
	led   *ledger.Ledger
	appr  *approval.Engine
	svc   *Service
	clock *clock
	loc   *time.Location
}

var people = []store.Principal{
	{ID: "alice", Name: "Alice", Role: "employee", DepartmentID: "platform", TeamID: "infra"},
	{ID: "erin", Name: "Erin", Role: "team_lead", DepartmentID: "platform", TeamID: "infra"},
	{ID: "bob", Name: "Bob", Role: "dept_head", DepartmentID: "platform"},
	{ID: "carol", Name: "Carol", Role: "employee", DepartmentID: "research"},
	{ID: "grace", Name: "Grace", Role: "executive"},
	{ID: "olivia", Name: "Olivia", Role: "ai_admin"},
}

func person(id string) store.Principal {
	for _, p := range people {
		if p.ID == id {
			p.Active = true
			return p
		}
	}
	panic(id)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 11, 27, 4, 0, 0, 0, time.UTC)} // 上海 12:00
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jev.db"), store.Options{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.SyncDirectory(context.Background(), []store.Department{{ID: "platform"}, {ID: "research"}},
		[]store.Team{{ID: "infra", DepartmentID: "platform", Name: "基础设施组"}}, people); err != nil {
		t.Fatal(err)
	}
	led := ledger.New(st, c.now).WithQuota(ledger.QuotaConfig{DailyBaseMicros: 25_000_000, MaxExtraPerDayMicros: 200_000_000, Location: loc})
	_, file, _, _ := runtime.Caller(0)
	reg, err := models.Load(filepath.Join(filepath.Dir(file), "..", "..", "config", "models.yaml"), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	appr := approval.New(st, led, approval.Config{QuotaLevels: func(a int64) int {
		if a <= 100_000_000 {
			return 1
		}
		return 2
	}, MaxPending: 5})
	hundred := int64(100_000_000)
	ans := NewAnswerer(AnswererConfig{Store: st, Ledger: led, Approvals: appr, Registry: reg, Location: loc,
		RaiseLevels: []LevelThreshold{{UpToMicros: &hundred, Levels: 1}, {Levels: 2}}, MaxRaiseDays: 30})
	return &fixture{t: t, ctx: context.Background(), st: st, led: led, appr: appr, svc: NewService(st, ans, 20, c.now), clock: c, loc: loc}
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.st.W.Exec(q, args...); err != nil {
		f.t.Fatalf("exec: %v", err)
	}
}

func (f *fixture) trace(id, principal, decision, rejectCode string, ago time.Duration) {
	f.t.Helper()
	f.exec(`INSERT INTO request_traces (jev_request_id, principal_id, department_id, received_at, endpoint, stream, decision, reject_code, reject_status)
		VALUES (?, ?, 'platform', ?, '/v1/chat/completions', 0, ?, nullif(?, ''), CASE WHEN ? = 'rejected' THEN 402 END)`,
		id, principal, store.Millis(f.clock.now().Add(-ago)), decision, rejectCode, decision)
}

func (f *fixture) ask(who, threadID, q string) *AskResult {
	f.t.Helper()
	res, err := f.svc.Ask(f.ctx, person(who), threadID, q)
	if err != nil {
		f.t.Fatalf("ask %q: %v", q, err)
	}
	return res
}

// AE9：最近一次被拒是额度耗尽时，回答包含已用、上限与刷新时间；带请求 ID 时针对该请求；别人的请求 ID 回答“找不到”。
func TestWhyRejectedUsesTheLatestRejectionOrTheGivenRequest(t *testing.T) {
	f := newFixture(t)
	f.trace("01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b", "alice", "rejected", "daily_quota_exhausted", time.Minute)
	f.trace("01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5c", "alice", "rejected", "model_not_permitted", time.Hour)
	f.trace("01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5d", "carol", "rejected", "budget_insufficient", time.Minute)
	res := f.ask("alice", "", "我刚才的请求为什么被拒了")
	if res.Intent != IntentWhyRejected || !res.Answered {
		t.Fatalf("answer = %+v", res)
	}
	for _, want := range []string{"已用 $0.00", "上限 $25.00", "11-28 00:00", "Asia/Shanghai", "提额"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("answer %q does not mention %q", res.Text, want)
		}
	}
	hrefs := map[string]bool{}
	for _, a := range res.Actions {
		hrefs[a.Href] = true
	}
	if !hrefs[hrefRaise] || !hrefs["#/requests/01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5b"] {
		t.Fatalf("actions = %+v", res.Actions)
	}
	res = f.ask("alice", res.ThreadID, "请求 01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5c 是怎么回事")
	if !strings.Contains(res.Text, explain.CategoryTitles[explain.CategoryModelNotAllowed]) {
		t.Fatalf("answer for a given request = %q", res.Text)
	}
	res = f.ask("alice", res.ThreadID, "01a2b3c4-d5e6-4f70-8a9b-0c1d2e3f4a5d")
	if !strings.Contains(res.Text, "找不到这个请求") || strings.Contains(res.Text, "预算") {
		t.Fatalf("someone else's request must not be explained: %q", res.Text)
	}
	if res := f.ask("erin", "", "为什么被拒"); !strings.Contains(res.Text, "最近 7 天没有找到") {
		t.Fatalf("no rejection: %q", res.Text)
	}
}

// 今日额度的回答与账本一致（提额后上限也对）。
func TestQuotaAnswerMatchesTheLedger(t *testing.T) {
	f := newFixture(t)
	r, err := f.appr.Submit(f.ctx, approval.Actor{ID: "alice", Role: "employee", DepartmentID: "platform", TeamID: "infra"},
		approval.Submission{Kind: approval.KindQuotaIncrease, Payload: json.RawMessage(`{"extra_micros_per_day":20000000,"days":2}`), Reason: "评测"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.appr.Decide(f.ctx, approval.Actor{ID: "erin", Role: "team_lead", DepartmentID: "platform", TeamID: "infra"}, r.ID,
		approval.DecisionApprove, "", nil); err != nil {
		t.Fatal(err)
	}
	q, _ := f.led.TodayQuota(f.ctx, "alice")
	res := f.ask("alice", "", "今天的额度还剩多少？")
	for _, want := range []string{explain.USD(q.LimitMicros), "临时提额 $20.00", "还剩 " + explain.USD(q.RemainingMicros), q.Day} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("quota answer %q does not mention %q", res.Text, want)
		}
	}
	if res := f.ask("grace", "", "我的额度"); !strings.Contains(res.Text, "不属于任何部门") {
		t.Errorf("executive quota answer = %q", res.Text)
	}
}

func TestRequestStatusListsEveryLevel(t *testing.T) {
	f := newFixture(t)
	r, err := f.appr.Submit(f.ctx, approval.Actor{ID: "alice", Role: "employee", DepartmentID: "platform", TeamID: "infra"},
		approval.Submission{Kind: approval.KindQuotaIncrease, Payload: json.RawMessage(`{"extra_micros_per_day":50000000,"days":6}`), Reason: "评测"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.appr.Decide(f.ctx, approval.Actor{ID: "erin", Role: "team_lead", DepartmentID: "platform", TeamID: "infra"}, r.ID,
		approval.DecisionApprove, "", nil); err != nil {
		t.Fatal(err)
	}
	res := f.ask("alice", "", "我的申请批了吗")
	for _, want := range []string{"审批中", "第 1 级 团队负责人：已通过", "第 2 级 部门负责人：待处理"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("status answer %q does not mention %q", res.Text, want)
		}
	}
	if res := f.ask("carol", "", "我的申请进度"); !strings.Contains(res.Text, "还没有提交过申请") {
		t.Errorf("no requests: %q", res.Text)
	}
}

// 去敏：问题里的 Key 与长随机串被替换后才保存；超过 500 字被截断。
func TestQuestionsAreRedactedAndTruncatedBeforeStorage(t *testing.T) {
	f := newFixture(t)
	res := f.ask("alice", "", "我的 key sk-bf-AbCdEf0123456789xyz 用不了")
	var stored string
	f.st.R.QueryRow(`SELECT text FROM support_messages WHERE thread_id = ? AND role = 'user'`, res.ThreadID).Scan(&stored)
	if strings.Contains(stored, "sk-bf-") || !strings.Contains(stored, "[已去除疑似密钥]") {
		t.Fatalf("stored question = %q", stored)
	}
	long := strings.Repeat("长", 600)
	res = f.ask("alice", "", long)
	f.st.R.QueryRow(`SELECT text FROM support_messages WHERE thread_id = ? AND role = 'user'`, res.ThreadID).Scan(&stored)
	if n := len([]rune(stored)); n != MaxQuestionChars {
		t.Fatalf("stored length = %d, want %d", n, MaxQuestionChars)
	}
	if _, err := f.svc.Ask(f.ctx, person("alice"), "", "   "); !errors.Is(err, ErrEmptyQuestion) {
		t.Fatalf("empty question: %v", err)
	}
}

func TestAskingIsRateLimitedPerPerson(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 20; i++ {
		f.ask("alice", "", "你好")
	}
	var limited *RateLimitedError
	if _, err := f.svc.Ask(f.ctx, person("alice"), "", "你好"); !errors.As(err, &limited) || limited.RetryAfter < time.Second {
		t.Fatalf("21st question: %v", err)
	}
	if _, err := f.svc.Ask(f.ctx, person("erin"), "", "你好"); err != nil {
		t.Fatalf("someone else is not limited: %v", err)
	}
	f.clock.add(time.Minute)
	if _, err := f.svc.Ask(f.ctx, person("alice"), "", "你好"); err != nil {
		t.Fatalf("after a minute: %v", err)
	}
}

// 转人工：答不了时同一条回答里就提供转人工；生成记录，AI 管理员标记已转交并记审计；员工看不到别人的会话。
func TestUnknownQuestionsOfferHandoffAndAdminsHandItOff(t *testing.T) {
	f := newFixture(t)
	res := f.ask("alice", "", "公司的报销流程是什么")
	if res.Answered || !res.OfferHandoff || res.Intent != IntentUnknown {
		t.Fatalf("unknown question = %+v", res)
	}
	if _, err := f.svc.Escalate(f.ctx, person("carol"), res.ThreadID, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone else escalating: %v", err)
	}
	if _, err := f.svc.Ask(f.ctx, person("carol"), res.ThreadID, "继续问"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("someone else asking in the thread: %v", err)
	}
	esc, err := f.svc.Escalate(f.ctx, person("alice"), res.ThreadID, "报销问题")
	if err != nil || esc.Status != "pending" {
		t.Fatalf("escalate = %+v err %v", esc, err)
	}
	again, err := f.svc.Escalate(f.ctx, person("alice"), res.ThreadID, "")
	if err != nil || again.ID != esc.ID {
		t.Fatalf("second escalation must return the same record: %+v err %v", again, err)
	}
	mine, _ := f.svc.Threads(f.ctx, "alice", 0)
	others, _ := f.svc.Threads(f.ctx, "carol", 0)
	if len(mine) != 1 || mine[0].Status != "escalated" || mine[0].Escalation == nil || len(mine[0].Messages) != 2 || len(others) != 0 {
		t.Fatalf("threads: mine %+v others %+v", mine, others)
	}
	view, err := f.svc.Admin(f.ctx, 7)
	if err != nil || view.Pending != 1 || view.Questions != 1 || view.Answered != 0 || view.ByIntent["unknown"] != 1 || len(view.Threads) != 1 {
		t.Fatalf("admin view = %+v err %v", view, err)
	}
	done, err := f.svc.Handoff(f.ctx, person("olivia"), esc.ID, "TICKET-123", "已转给行政")
	if err != nil || done.Status != "handed_off" || done.ExternalRef != "TICKET-123" || done.HandedOffBy != "olivia" {
		t.Fatalf("handoff = %+v err %v", done, err)
	}
	// 管理员的转交备注单独保存，不能覆盖员工转人工时写的补充说明。
	if done.Note != "报销问题" || done.HandoffNote != "已转给行政" {
		t.Fatalf("notes after handoff: employee %q, admin %q", done.Note, done.HandoffNote)
	}
	if _, err := f.svc.Handoff(f.ctx, person("olivia"), esc.ID, "", ""); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("second handoff: %v", err)
	}
	if _, err := f.svc.Handoff(f.ctx, person("olivia"), "missing", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown escalation: %v", err)
	}
	var audits int
	f.st.R.QueryRow(`SELECT count(*) FROM audit_log WHERE object_type = 'support_escalation' AND action IN ('support.escalate', 'support.handoff')`).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audits = %d", audits)
	}
}

// 保留：超过保留天数的问答消息在清扫后被删除，未超期的保留。
func TestOldMessagesArePurged(t *testing.T) {
	f := newFixture(t)
	old := f.ask("alice", "", "你好")
	f.clock.add(91 * 24 * time.Hour)
	fresh := f.ask("alice", "", "今天的额度还剩多少？")
	n, err := f.svc.Purge(f.ctx, 90)
	if err != nil || n != 2 {
		t.Fatalf("purged %d (%v), want the 2 old messages", n, err)
	}
	var remaining int
	f.st.R.QueryRow(`SELECT count(*) FROM support_messages`).Scan(&remaining)
	if remaining != 2 {
		t.Fatalf("remaining messages = %d", remaining)
	}
	var threads int
	f.st.R.QueryRow(`SELECT count(*) FROM support_threads WHERE id = ?`, old.ThreadID).Scan(&threads)
	if threads != 0 {
		t.Fatal("an empty old thread must be removed")
	}
	f.st.R.QueryRow(`SELECT count(*) FROM support_threads WHERE id = ?`, fresh.ThreadID).Scan(&threads)
	if threads != 1 {
		t.Fatal("a recent thread must be kept")
	}
}

func TestEveryIntentProducesAnAnswer(t *testing.T) {
	f := newFixture(t)
	for _, q := range []string{"你好", "怎么提额", "我的 key 在哪里看", "怎么申请新的 key", "有哪些模型可以用", "我这周用了多少", "转人工"} {
		res := f.ask("alice", "", q)
		if res.Text == "" || res.Intent == IntentUnknown {
			t.Errorf("%q: %+v", q, res)
		}
	}
	res := f.ask("alice", "", "怎么提额")
	for _, want := range []string{"1–30 天", "$100.00 以内由团队负责人审批", "团队负责人 → 部门负责人", "$25.00"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("raise answer %q does not mention %q", res.Text, want)
		}
	}
}

func TestAnswerEnglish(t *testing.T) {
	f := newFixture(t)
	enCtx := WithLang(f.ctx, "en")
	for _, q := range []string{"hello", "quota", "increase quota", "where is my key", "new key", "models", "usage", "human", "unrecognized question xyz"} {
		res, err := f.svc.Ask(enCtx, person("alice"), "", q)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		if res.Text == "" {
			t.Fatalf("%q: empty text", q)
		}
		for _, r := range res.Text {
			if unicode.Is(unicode.Han, r) {
				t.Fatalf("%q: English support response contains Han characters: %q", q, res.Text)
			}
		}
		for _, act := range res.Actions {
			for _, r := range act.Label {
				if unicode.Is(unicode.Han, r) {
					t.Fatalf("%q: English action label contains Han characters: %q", q, act.Label)
				}
			}
		}
	}
}
