// 审批与我的申请：载荷校验、文案、审批对话框（驳回必填原因、带步骤号、409 刷新）、提交与撤回。
import test from "node:test";
import assert from "node:assert/strict";
import { button, click, find, findAll, installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const mine = await import("../views/my-requests.js");
const approvals = await import("../views/approvals.js");
const { setTimeZone } = await import("../format.js");
setTimeZone("Asia/Shanghai");

const pendingQuota = {
  id: "ar1", kind: "quota_increase", requester_id: "alice", requester_name: "Alice", team_name: "平台基础设施",
  payload: { extra_micros_per_day: 10_000_000, days: 3 }, amount_micros: 30_000_000, reason: "季度评测", status: "pending",
  current_step: 1, total_steps: 2, created_at: "2026-11-28T01:00:00Z", can_decide: true, can_cancel: false,
  steps: [
    { step_no: 0, level: 1, scope_kind: "team", decision: "approved", decided_by: "erin", comment: "同意" },
    { step_no: 1, level: 2, scope_kind: "department" },
  ],
  requester_usage: {
    today: { day: "2026-11-28", limit_micros: 25_000_000, settled_micros: 20_000_000, held_micros: 0 },
    last_7_days: [{ settled_micros: 10_000_000, held_micros: 0 }, { settled_micros: 20_000_000, held_micros: 0 }],
  },
};

test("quota payload: dollars to micro-USD, positive whole days", () => {
  assert.deepEqual(mine.quotaPayload("10", "3"), { extra_micros_per_day: 10_000_000, days: 3 });
  assert.deepEqual(mine.quotaPayload("$0.5", " 7 "), { extra_micros_per_day: 500_000, days: 7 });
  assert.throws(() => mine.quotaPayload("0", "3"), /大于 0/);
  assert.throws(() => mine.quotaPayload("abc", "3"), /金额/);
  assert.throws(() => mine.quotaPayload("10", "0"), /正整数/);
  assert.throws(() => mine.quotaPayload("10", "1.5"), /正整数/);
});

test("new key payload requires models, a policy and a purpose", () => {
  assert.deepEqual(mine.newKeyPayload(["m1"], "30", "downgrade", " 客服 "), { models: ["m1"], validity_days: 30, budget_policy: "downgrade", purpose: "客服" });
  assert.throws(() => mine.newKeyPayload([], "30", "downgrade", "x"), /至少选择一个模型/);
  assert.throws(() => mine.newKeyPayload(["m1"], "30", "maybe", "x"), /处理方式/);
  assert.throws(() => mine.newKeyPayload(["m1"], "30", "reject", "  "), /用途/);
});

test("summaries, waiting level and results read in plain language", () => {
  assert.equal(mine.requestSummary(pendingQuota), "每天增加 $10.00，共 3 天（合计 $30.00）");
  assert.equal(mine.waitingText(pendingQuota), "等待部门负责人审批（第 2 / 2 级）");
  assert.equal(mine.resultText({ ...pendingQuota, status: "approved", result: { start_day: "2026-11-28", end_day: "2026-11-30" } }), "已生效：2026-11-28 至 2026-11-30，到期自动恢复");
  assert.match(mine.requestSummary({ kind: "new_key", payload: { models: ["a", "b"], validity_days: 7, budget_policy: "reject", purpose: "评测" } }), /新 Key：a、b，有效期 7 天，额度不足时直接拒绝；用途：评测/);
  assert.equal(mine.resultText({ kind: "new_key", status: "approved" }), "Key 已签发，可在“我的 AI”中查看");
});

test("submit errors map to guidance", () => {
  assert.match(mine.submitErrorText({ code: "quota_extra_limit", message: "x" }), /合计上限/);
  assert.match(mine.submitErrorText({ code: "no_approver" }), /AI 管理员/);
  assert.match(mine.submitErrorText({ code: "too_many_pending" }), /撤回/);
});

test("approver sees the requester's usage; step numbers start at 0", () => {
  assert.equal(approvals.usageText(pendingQuota.requester_usage), "今天已用 $20.00 / 上限 $25.00（80%）；近 7 天合计 $30.00");
  assert.equal(approvals.isFinalStep(pendingQuota), true);
  assert.equal(approvals.isFinalStep({ ...pendingQuota, current_step: 0 }), false);
  assert.equal(mine.waitingText({ ...pendingQuota, current_step: 0 }), "等待团队负责人审批（第 1 / 2 级）");
});

function decideSetup(apiImpl, approve) {
  const calls = [];
  let reloads = 0;
  const ctx = { api: async (...a) => { calls.push(a); return apiImpl(...a); }, announce() {} };
  const d = approvals.decide(ctx, pendingQuota, approve, () => { reloads++; });
  return { d, calls, reloads: () => reloads };
}

test("rejecting without a reason is blocked before any request", async () => {
  const s = decideSetup(async () => ({}), false);
  await click(button(s.d.el, "确认驳回"));
  assert.equal(s.calls.length, 0);
  assert.match(s.d.err.textContent, /必须填写原因/);
  s.d.close();
});

test("approving sends the visible step and closes on success", async () => {
  const s = decideSetup(async () => ({}), true);
  s.d.reason.value = "  同意，注意用量 ";
  await click(button(s.d.el, "确认通过"));
  assert.deepEqual(s.calls[0], ["POST", "/approval-requests/ar1/approve", { step: 1, comment: "同意，注意用量" }]);
  assert.equal(s.d.el.open, false);
  assert.equal(s.reloads(), 1);
});

test("a 409 conflict keeps the dialog open, explains and refreshes the list", async () => {
  const s = decideSetup(async () => { throw Object.assign(new Error("changed"), { status: 409, code: "conflict" }); }, false);
  s.d.reason.value = "预算不足";
  await click(button(s.d.el, "确认驳回"));
  assert.deepEqual(s.calls[0][2], { step: 1, reason: "预算不足" });
  assert.match(s.d.err.textContent, /状态已变化/);
  assert.equal(s.d.el.open, true);
  assert.equal(s.reloads(), 1);
  s.d.close();
});

test("an over-limit approval explains the cap and does not pretend the state changed", async () => {
  const s = decideSetup(async () => { throw Object.assign(new Error("x"), { status: 409, code: "quota_extra_limit" }); }, true);
  await click(button(s.d.el, "确认通过"));
  assert.match(s.d.err.textContent, /合计上限/);
  assert.equal(s.reloads(), 0);
  s.d.close();
});

test("the submit button is disabled while the request is in flight", async () => {
  let resolve;
  const s = decideSetup(() => new Promise((r) => { resolve = r; }), true);
  const ok = button(s.d.el, "确认通过");
  const pending = click(ok);
  assert.equal(ok.disabled, true);
  await click(ok); // 第二次点击被忽略
  resolve({});
  await pending;
  assert.equal(s.calls.length, 1);
});

test("the quota form validates before submitting and submits the payload", async () => {
  const calls = [];
  let reloads = 0;
  const ctx = { api: async (...a) => { calls.push(a); return { status: "pending", current_step: 0, total_steps: 1, steps: [{ step_no: 0, level: 1 }] }; }, announce(t) { this.said = t; } };
  const d = mine.quotaForm(ctx, () => { reloads++; });
  const [amount, days] = [find(d.el, (n) => n.tagName === "INPUT" && n.getAttribute("type") === "text"), find(d.el, (n) => n.getAttribute("type") === "number")];
  const reason = find(d.el, (n) => n.tagName === "TEXTAREA");
  amount.value = "abc";
  await click(button(d.el, "提交申请"));
  assert.equal(calls.length, 0);
  amount.value = "5";
  days.value = "2";
  await click(button(d.el, "提交申请"));
  assert.equal(calls.length, 0, "reason is required");
  reason.value = "评测";
  await click(button(d.el, "提交申请"));
  assert.deepEqual(calls[0].slice(0, 3), ["POST", "/approval-requests", { kind: "quota_increase", payload: { extra_micros_per_day: 5_000_000, days: 2 }, reason: "评测" }]);
  assert.match(calls[0][3].idempotencyKey, /^[0-9a-f-]{36}$/);
  assert.equal(ctx.said, "已提交，等待团队负责人审批（第 1 / 1 级）");
  assert.equal(reloads, 1);
});

// 评审 #10：超时后服务端可能已经建好申请；同一个对话框里内容不变的重试复用幂等键，内容改了才换新键。
test("retrying a timed-out submission reuses the idempotency key until the content changes", async () => {
  const keys = [];
  let fail = 2;
  const ctx = {
    api: async (method, path, body, opts) => {
      keys.push(opts.idempotencyKey);
      if (fail-- > 0) throw Object.assign(new Error("请求超时，请稍后重试。"), { status: 0, code: "timeout" });
      return { status: "pending", current_step: 0, total_steps: 1, steps: [{ step_no: 0, level: 1 }] };
    },
    announce() {},
  };
  const d = mine.quotaForm(ctx, () => {});
  const amount = find(d.el, (n) => n.tagName === "INPUT" && n.getAttribute("type") === "text");
  const days = find(d.el, (n) => n.getAttribute("type") === "number");
  const reason = find(d.el, (n) => n.tagName === "TEXTAREA");
  amount.value = "5";
  days.value = "2";
  reason.value = "评测";
  await click(button(d.el, "提交申请"));
  await click(button(d.el, "提交申请"));
  assert.equal(keys[0], keys[1], "the same content retries with the same key");
  assert.equal(d.el.open, true, "the dialog stays open after a failure");
  amount.value = "6";
  await click(button(d.el, "提交申请"));
  assert.notEqual(keys[2], keys[1], "changed content gets a new key");
  assert.equal(d.el.open, false);
});

test("my requests opens the quota form from ?new=quota_increase", async () => {
  const root = doc.createElement("div");
  await mine.render(root, { api: async () => ({ items: [] }), params: { new: "quota_increase" }, me: { id: "alice" }, announce() {} });
  const dialogEl = find(doc.body, (n) => n.tagName === "DIALOG" && n.open);
  assert.ok(dialogEl, "the form is open");
  assert.match(dialogEl.textContent, /申请临时提额/);
  dialogEl.close();
});

test("the approvals board renders cards with steps and decision buttons only when allowed", async () => {
  const root = doc.createElement("div");
  const other = { ...pendingQuota, id: "ar2", can_decide: false, requester_usage: undefined };
  await approvals.render(root, { api: async () => ({ items: [pendingQuota, other] }), params: {}, me: { id: "bob", role: "dept_head" }, announce() {} });
  const text = root.textContent;
  assert.match(text, /Alice（平台基础设施）/);
  assert.match(text, /团队负责人 已通过 erin/);
  assert.match(text, /今天已用 \$20\.00/);
  const decideButtons = findAll(root, (n) => n.tagName === "BUTTON" && /通过并生效|驳回/.test(n.textContent));
  assert.equal(decideButtons.length, 2, "only the decidable request has approve + reject");
});
