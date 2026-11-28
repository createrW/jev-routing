// 各角色页面：Key 分配、异常请求、团队用量、智能助手、问答运营与开发者看板的渲染与数据转换。
import test from "node:test";
import assert from "node:assert/strict";
import { button, click, find, findAll, flush, installRichDocument, walk } from "./fakedom.mjs";

const doc = installRichDocument();
const adminKeys = await import("../views/admin-keys.js");
const anomalies = await import("../views/anomalies.js");
const teamUsage = await import("../views/team-usage.js");
const support = await import("../views/support.js");
const supportAdmin = await import("../views/support-admin.js");
const dev = await import("../views/dev-overview.js");
const { setTimeZone } = await import("../format.js");
setTimeZone("Asia/Shanghai");

const ctxWith = (responses, me = { id: "olivia", role: "ai_admin" }) => {
  const calls = [];
  return {
    calls,
    ctx: {
      api: async (method, path, body) => {
        calls.push([method, path, body]);
        const r = typeof responses === "function" ? responses(method, path, body) : responses[path];
        if (r instanceof Error) throw r;
        return r;
      },
      params: {}, me, announce() {},
    },
  };
};

// ---- Key 分配 ----

const person = (over) => ({
  id: "alice", name: "Alice", role: "employee", department_id: "platform", team_id: "platform-infra", active: true, ai_user: true, ai_suspended: false,
  quota_today: { day: "2026-11-28", limit_micros: 25_000_000, settled_micros: 20_000_000, held_micros: 0 },
  keys: [{ id: "g1", kind: "default", key_prefix: "sk-bf-a", effective_status: "active" }], ...over,
});

test("principal rows offer suspend, or reprovision when suspended or missing a default key", () => {
  const ok = adminKeys.principalViewModel(person({}));
  assert.equal(ok.status, "正常");
  assert.deepEqual(ok.actions, ["suspend"]);
  assert.equal(ok.quota, "$20.00 / $25.00");
  assert.equal(ok.pct, 80);
  assert.equal(ok.keys[0].revocable, true);
  const suspended = adminKeys.principalViewModel(person({ ai_suspended: true, suspended_reason: "离职交接", suspended_by: "olivia", keys: [] }));
  assert.equal(suspended.status, "已停用");
  assert.deepEqual(suspended.actions, ["reprovision"]);
  assert.match(suspended.hint, /离职交接/);
  const missing = adminKeys.principalViewModel(person({ keys: [{ id: "g0", kind: "default", key_prefix: "sk-bf-o", effective_status: "revoked" }] }));
  assert.equal(missing.status, "缺少默认 Key");
  assert.deepEqual(missing.actions, ["suspend", "reprovision"]);
  assert.equal(missing.keys[0].revocable, false);
  const exec = adminKeys.principalViewModel(person({ id: "grace", role: "executive", ai_user: false, department_id: "", team_id: "", quota_today: null, keys: [] }));
  assert.equal(exec.status, "非 AI 用户");
  assert.deepEqual(exec.actions, []);
});

test("the filter matches name, id, department or team", () => {
  assert.equal(adminKeys.matches(person({}), "ALI"), true);
  assert.equal(adminKeys.matches(person({}), "infra"), true);
  assert.equal(adminKeys.matches(person({}), "research"), false);
  assert.equal(adminKeys.matches(person({}), " "), true);
});

test("suspending requires a reason and posts it", async () => {
  const { ctx, calls } = ctxWith((m, p) => (p === "/admin/keys" ? { quota_day: "2026-11-28", items: [person({})], tasks: [], summary: { principals: 1, ai_users: 1 } } : { changed: true }));
  const root = doc.createElement("div");
  await adminKeys.render(root, ctx);
  assert.match(root.textContent, /Alice/);
  await click(button(root, "停用"));
  const d = find(doc.body, (n) => n.tagName === "DIALOG" && n.open);
  await click(button(d, "确认停用"));
  assert.equal(calls.filter(([m]) => m === "POST").length, 0, "no reason, no request");
  find(d, (n) => n.tagName === "TEXTAREA").value = "账号共享";
  await click(button(d, "确认停用"));
  assert.deepEqual(calls.find(([m]) => m === "POST"), ["POST", "/admin/principals/alice/suspend", { reason: "账号共享" }]);
});

// 评审 #13：撤销时遇到 409（已被别人处理），对话框说“已为你刷新”，列表也真的重新加载。
test("a 409 while revoking keeps the dialog open and reloads the list", async () => {
  let loads = 0;
  const conflict = Object.assign(new Error("conflict"), { status: 409, code: "conflict" });
  const { ctx } = ctxWith((m, p) => {
    if (p === "/admin/keys") { loads++; return { quota_day: "2026-11-28", items: [person({})], tasks: [], summary: {} }; }
    return conflict;
  });
  const root = doc.createElement("div");
  await adminKeys.render(root, ctx);
  assert.equal(loads, 1);
  await click(button(root, "撤销"));
  const d = find(doc.body, (n) => n.tagName === "DIALOG" && n.open);
  find(d, (n) => n.tagName === "TEXTAREA").value = "泄漏";
  await click(button(d, "确认撤销"));
  await flush();
  assert.equal(loads, 2, "the list is reloaded after the conflict");
  assert.equal(d.open, true, "the dialog stays open with the explanation");
  assert.match(d.textContent, /刷新/);
  d.close();
});

// 评审 #12：重新加载进行中时在筛选框输入，不会丢掉新数据，人员表与任务表来自同一次加载。
test("typing in the filter during a reload does not discard the new data", async () => {
  const first = { quota_day: "2026-11-28", items: [person({})], tasks: [{ id: "t-old", kind: "issue", grant_id: "g1", principal_id: "alice", attempts: 1, next_attempt_at: "2026-11-28T01:00:00Z" }], summary: {} };
  const second = { quota_day: "2026-11-28", items: [person({}), person({ id: "amy", name: "Amy" })], tasks: [], summary: {} };
  let release;
  let n = 0;
  const { ctx } = ctxWith((m, p) => {
    if (p !== "/admin/keys") return {};
    n++;
    return n === 1 ? first : new Promise((r) => { release = () => r(second); });
  });
  const root = doc.createElement("div");
  await adminKeys.render(root, ctx);
  assert.match(root.textContent, /t-old/);
  const reload = click(button(root, "刷新"));
  const filter = find(root, (n2) => n2.tagName === "INPUT" && n2.getAttribute("type") === "search");
  filter.value = "a";
  for (const f of filter.listeners.input || []) f({});
  release();
  await reload;
  await flush();
  assert.match(root.textContent, /Amy/, "the people table shows the new data");
  assert.doesNotMatch(root.textContent, /t-old/, "the task table comes from the same load");
  // 加载结束后，筛选在本地重绘。
  filter.value = "amy";
  for (const f of filter.listeners.input || []) f({});
  assert.doesNotMatch(find(root, (n2) => n2.tagName === "TABLE").textContent, /Alice/);
});

// ---- 异常请求 ----

test("anomaly categories follow the server order and skip normal", () => {
  const rows = anomalies.categoryRows({ order: ["quota_exhausted", "normal", "upstream_failed"], counts: { quota_exhausted: 2, upstream_failed: 0, normal: 9 },
    titles: { quota_exhausted: "今天的额度用完了", upstream_failed: "上游失败" } });
  assert.deepEqual(rows.map((r) => [r.category, r.count, r.title]), [["quota_exhausted", 2, "今天的额度用完了"], ["upstream_failed", 0, "上游失败"]]);
});

test("the anomaly list links each request and shows the explanation as plain text", async () => {
  const hostile = '<img src=x onerror="alert(1)">';
  const { ctx } = ctxWith({ "/admin/anomalies?days=7": { days: 7, since: "2026-11-21T00:00:00Z", order: ["quota_exhausted"], counts: { quota_exhausted: 1 }, titles: { quota_exhausted: "额度用完" },
    recent: [{ jev_request_id: "r1", received_at: "2026-11-28T01:00:00Z", principal_id: "alice", decision: "rejected", explanation: { category: "quota_exhausted", title: "额度用完", text: hostile } }], truncated: false } });
  const root = doc.createElement("div");
  await anomalies.render(root, ctx);
  assert.ok(find(root, (n) => n.tagName === "A" && n.getAttribute("href") === "#/requests/r1"));
  assert.ok(root.textContent.includes(hostile), "explanation inserted as text");
  walk(root, (n) => { if (n.nodeType === 1) assert.notEqual(n.tagName, "IMG"); });
});

// ---- 团队用量 ----

test("team view sums members and sorts by usage", () => {
  const vm = teamUsage.teamViewModel({
    team_id: "", team_name: "", department_id: "platform",
    days: [{ day: "2026-11-27", settled_micros: 1_000_000, held_micros: 0 }, { day: "2026-11-28", settled_micros: 3_000_000, held_micros: 500_000 }],
    members: [
      { principal_id: "a", name: "A", days: [{ day: "2026-11-27", limit_micros: 25_000_000, settled_micros: 0, held_micros: 0 }, { day: "2026-11-28", limit_micros: 25_000_000, settled_micros: 500_000, held_micros: 0 }] },
      { principal_id: "b", name: "B", days: [{ day: "2026-11-27", limit_micros: 25_000_000, settled_micros: 1_000_000, held_micros: 0 }, { day: "2026-11-28", limit_micros: 25_000_000, settled_micros: 2_500_000, held_micros: 500_000 }] },
    ],
  });
  assert.equal(vm.name, "未分配团队的成员");
  assert.equal(vm.sum, 4_500_000);
  assert.equal(vm.today, 3_500_000);
  assert.deepEqual(vm.members.map((m) => m.id), ["b", "a"]);
  assert.equal(vm.members[0].todayUsed, 3_000_000);
  assert.equal(vm.members[0].pct, 12);
  assert.deepEqual(vm.members[0].peak, { micros: 3_000_000, day: "2026-11-28" });
  assert.equal(vm.members[0].avg, 2_000_000);
});

test("changing the range reloads with the new days", async () => {
  const { ctx, calls } = ctxWith(() => ({ from: "2026-11-22", to: "2026-11-28", teams: [] }), { id: "erin", role: "team_lead" });
  const root = doc.createElement("div");
  await teamUsage.render(root, ctx);
  assert.equal(calls[0][1], "/usage/teams?days=14");
  const select = find(root, (n) => n.tagName === "SELECT");
  select.value = "7";
  await Promise.all(select.listeners.change.map((f) => f()));
  assert.equal(calls[1][1], "/usage/teams?days=7");
});

// ---- 智能助手 ----

test("assistant actions only allow console routes", () => {
  const out = support.safeActions([
    { label: "我的 AI", href: "#/me" },
    { label: "x", href: "javascript:alert(1)" },
    { label: "y", href: "//evil.example" },
    { label: "z", href: "#//evil" },
    { label: "申请", href: "#/me/requests?new=quota_increase" },
    { href: "#/me" },
  ]);
  assert.deepEqual(out.map((a) => a.href), ["#/me", "#/me/requests?new=quota_increase"]);
});

test("asking shows the answer as text, keeps the thread and offers handoff when unanswered", async () => {
  const replies = [
    { thread_id: "t1", question: "我今天还剩多少？", intent: "quota_today", text: "今天还剩 $5.00", answered: true, offer_handoff: false, actions: [{ label: "查看我的 AI", href: "#/me" }] },
    { thread_id: "t1", question: "帮我改合同", intent: "unknown", text: "这个问题我答不了", answered: false, offer_handoff: true, actions: [] },
  ];
  const { ctx, calls } = ctxWith((m, p) => (p === "/support/threads" ? { items: [] } : p === "/support/ask" ? replies.shift() : { id: "e1", status: "pending" }), { id: "alice", role: "employee" });
  const root = doc.createElement("div");
  await support.render(root, ctx);
  const form = find(root, (n) => n.tagName === "FORM");
  const input = find(form, (n) => n.tagName === "TEXTAREA");
  input.value = "我今天还剩多少？";
  await Promise.all(form.listeners.submit.map((f) => f({ preventDefault() {} })));
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(calls.find(([, p]) => p === "/support/ask")[2], { question: "我今天还剩多少？" });
  assert.match(root.textContent, /今天还剩 \$5\.00/);
  assert.ok(find(root, (n) => n.tagName === "A" && n.getAttribute("href") === "#/me"));
  assert.equal(button(root, "转人工"), null);
  input.value = "帮我改合同";
  await Promise.all(form.listeners.submit.map((f) => f({ preventDefault() {} })));
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(calls.filter(([, p]) => p === "/support/ask")[1][2], { thread_id: "t1", question: "帮我改合同" });
  await click(button(root, "转人工"));
  assert.ok(calls.some(([m, p]) => m === "POST" && p === "/support/threads/t1/escalate"));
  assert.match(root.textContent, /已转人工/);
});

// 评审 #15：历史对话加载完之前不能提问；加载完后的提问延续历史里未转人工的对话。
test("the assistant waits for the history before asking and then continues the open thread", async () => {
  let release;
  const history = { items: [{ id: "t-old", status: "open", messages: [{ role: "user", text: "昨天的问题", created_at: "2026-11-27T01:00:00Z" }] }] };
  const { ctx, calls } = ctxWith((m, p) => {
    if (p === "/support/threads") return new Promise((r) => { release = () => r(history); });
    return { thread_id: "t-old", question: "今天呢？", intent: "quota_today", text: "今天还剩 $5.00", answered: true, actions: [] };
  }, { id: "alice", role: "employee" });
  const root = doc.createElement("div");
  const rendering = support.render(root, ctx);
  const form = find(root, (n) => n.tagName === "FORM");
  const input = find(form, (n) => n.tagName === "TEXTAREA");
  assert.equal(button(form, "提问").disabled, true, "asking is disabled while the history loads");
  input.value = "今天呢？";
  await Promise.all(form.listeners.submit.map((f) => f({ preventDefault() {} })));
  assert.equal(calls.filter(([, p]) => p === "/support/ask").length, 0);
  assert.match(form.textContent, /正在加载历史对话/);
  release();
  await rendering;
  assert.equal(button(form, "提问").disabled, false);
  await Promise.all(form.listeners.submit.map((f) => f({ preventDefault() {} })));
  await new Promise((r) => setTimeout(r, 0));
  assert.deepEqual(calls.find(([, p]) => p === "/support/ask")[2], { thread_id: "t-old", question: "今天呢？" });
  assert.match(root.textContent, /昨天的问题/);
  assert.match(root.textContent, /今天还剩 \$5\.00/);
});

test("assistant rate limits show the wait time", () => {
  assert.equal(support.askErrorText({ status: 429, retryAfter: 12 }), "提问太频繁，请 12 秒后再试。");
  assert.match(support.askErrorText({ status: 503 }), /暂时不可用/);
});

// ---- 问答运营 ----

test("support admin lists escalations and records a handoff", async () => {
  const data = { days: 7, questions: 4, answered: 3, by_intent: { quota_today: 3, unknown: 1 }, pending_escalations: 1,
    escalations: [{ id: "e1", thread_id: "t1", principal_id: "alice", status: "pending", note: "急", created_at: "2026-11-28T01:00:00Z" }],
    recent_threads: [{ id: "t1", principal_id: "alice", status: "escalated", updated_at: "2026-11-28T01:00:00Z", messages: [{ role: "user", text: "帮我改合同" }, { role: "bot", text: "答不了", intent: "unknown", answered: false }] }] };
  const { ctx, calls } = ctxWith((m, p) => (m === "GET" ? data : { id: "e1", status: "handed_off" }));
  const root = doc.createElement("div");
  await supportAdmin.render(root, ctx);
  const text = root.textContent;
  assert.match(text, /75\.0%/);
  assert.match(text, /今天的额度/);
  assert.match(text, /未识别（未能回答）/);
  await click(button(root, "登记已转交"));
  const d = find(doc.body, (n) => n.tagName === "DIALOG" && n.open);
  find(d, (n) => n.tagName === "INPUT").value = "OA-123";
  await click(button(d, "确认已转交"));
  assert.deepEqual(calls.find(([m]) => m === "POST"), ["POST", "/admin/support/escalations/e1/handoff", { external_ref: "OA-123", note: "" }]);
});

// ---- 开发者看板 ----

test("bytes and uptime formatting", () => {
  assert.equal(dev.bytes(512), "512 B");
  assert.equal(dev.bytes(1536), "1.5 KB");
  assert.equal(dev.bytes(5 * 1024 * 1024), "5.0 MB");
  assert.equal(dev.uptime(59), "0 分 59 秒");
  assert.equal(dev.uptime(3 * 3600 + 120), "3 小时 2 分");
  assert.equal(dev.uptime(90000), "1 天 1 小时 0 分");
});

test("the overview renders every section and only says whether credentials are configured", () => {
  const o = {
    generated_at: "2026-11-28T01:00:00Z",
    server: { version: "0.3.0", go_version: "go1.24", os: "darwin", arch: "arm64", cpus: 8, started_at: "2026-11-28T00:00:00Z", uptime_seconds: 3600, goroutines: 42, memory: { heap_alloc_bytes: 1048576, sys_bytes: 4194304, num_gc: 3 } },
    services: { listen: "127.0.0.1:8080", gateway: "POST /v1/chat/completions", control_plane: "/jev/api/v1", console: "/jev/", bifrost_console: "/", health: "/jev/healthz", readiness: "/jev/readyz", providers: { mockllm: "http://127.0.0.1:9000" }, jev: { mode: "mock", host: "" } },
    concurrency: { per_key_limit: 4, gateway: { in_flight: 1, capacity: 256, top_keys: [{ grant_id: "g1", in_flight: 1 }] }, jev: { state: "closed", in_flight: 0, max_concurrency: 8, consecutive_failures: 0, failure_threshold: 5 } },
    database: { path: ".devenv/run/jev.db", stats: { file_bytes: 2048, wal_bytes: 1024, journal_mode: "wal", page_size: 4096, page_count: 10, freelist_count: 0, schema_version: 4, rows: { request_traces: 12, grants: 11 }, open_reconciliation_items: 0 } },
    traffic: { last_hour: { window_minutes: 60, total: 3, by_decision: { admitted: 2, rejected: 1 }, by_reject_code: { quota_exhausted: 1 }, by_served_model: { "mockllm/cheap-mini": 2 }, by_route_source: { jev: 2 }, latency_p50_ms: 120, latency_p95_ms: 400, latency_samples: 2 } },
    jobs: { robot: { running: true, last_loop_at: "2026-11-28T00:59:00Z", pending: { issue: 1 }, oldest_pending_seconds: 3, failing: 0, last_provision: { issued: 1, revoked: 0 }, last_drift: { expired: 0 } }, reconciler: { status: "not_run" } },
    models: { enabled: [{ id: "mockllm/cheap-mini", tier: "cheap", input_micro_usd_per_mtok: 150000, output_micro_usd_per_mtok: 600000, context_window: 128000, supports: { stream: true, tools: false } }], disabled: [] },
    evals: { routing: { status: "not_run", disclaimer: "mock provider 结果，只证明工程行为，不代表回答质量。" }, support_intents: { status: "ok", total: 64, correct: 63, accuracy: 0.984, handoff_total: 6, handoff_missed: 0, misses: [{ text: "q", want: "usage", got: "quota_today" }], note: "规则识别" } },
    settings: { "quota.daily_base_micro_usd": 25000000, "jev.mode": "mock" },
    security: { dev_mode: true, listen_loopback: true, tls: false, allowed_hosts: ["localhost"], console_csp: true, principal_tokens_loaded: 11, principal_tokens_missing: 0,
      bifrost_admin_credential_configured: true, encryption_key_configured: true, jev_api_key_configured: false, jev_send_content: false },
  };
  const node = dev.overviewNode(o);
  const text = node.textContent;
  for (const want of ["127.0.0.1:8080", "256", "迁移版本", "request_traces", "p50 120 ms", "运行中", "98.4%", "已加载 11，缺失 0", "quota.daily_base_micro_usd", "mock provider 结果"]) {
    assert.ok(text.includes(want), "missing " + want);
  }
  const cards = findAll(node, (n) => n.tagName === "SECTION");
  assert.ok(cards.length >= 9, "server, services, concurrency, database, traffic, jobs, models, evals, security");
});

test("the overview tolerates missing sections", () => {
  const node = dev.overviewNode({ generated_at: "2026-11-28T01:00:00Z" });
  assert.match(node.textContent, /数据生成于/);
});
