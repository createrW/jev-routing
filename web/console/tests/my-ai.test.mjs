// “我的 AI”：额度展示、Key 的可用操作与“查看 Key”对话框（明文只在对话框内，关闭即清除）。
import test from "node:test";
import assert from "node:assert/strict";
import { button, click, find, installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const { quotaViewModel, keyViewModel, revealErrorMessage, revealFlow, usageRows, render } = await import("../views/my-ai.js");
const { setTimeZone } = await import("../format.js");
setTimeZone("Asia/Shanghai");

const quota = {
  day: "2026-11-28", limit_micros: 35_000_000, base_micros: 25_000_000, extra_micros: 10_000_000, settled_micros: 20_000_000, held_micros: 1_500_000,
  remaining_micros: 13_500_000, reset_at: "2026-11-28T16:00:00Z",
  overrides: [{ approval_request_id: "ar1", extra_micros_per_day: 10_000_000, start_day: "2026-11-27", end_day: "2026-12-03" }],
};

test("quota shows used = settled + held, the split and the reset time in the enterprise timezone", () => {
  const q = quotaViewModel(quota);
  assert.equal(q.used, "$21.50");
  assert.equal(q.limit, "$35.00");
  assert.equal(q.remaining, "$13.50");
  assert.equal(q.pct, 61.4);
  assert.equal(q.tone, "ok");
  assert.equal(q.extra, "$10.00");
  assert.equal(q.resetAt, "2026-11-29 00:00:00");
  assert.deepEqual(q.overrides, ["临时提额 +$10.00/天，2026-11-27 至 2026-12-03，到期自动恢复"]);
});

test("quota tones warn at 70% and turn red when exhausted or overrun", () => {
  assert.equal(quotaViewModel({ ...quota, settled_micros: 26_000_000, held_micros: 0, remaining_micros: 9_000_000 }).tone, "warn");
  const over = quotaViewModel({ ...quota, extra_micros: 0, limit_micros: 25_000_000, settled_micros: 26_000_000, held_micros: 0, remaining_micros: -1_000_000 });
  assert.equal(over.tone, "danger");
  assert.equal(over.exhausted, true);
  assert.equal(over.remaining, "$0.00", "never shows a negative remaining amount");
  assert.equal(over.pct, 100);
});

test("keys: active can be viewed, issuing can be refreshed, revoked shows the reason", () => {
  const active = keyViewModel({ id: "g1", kind: "default", key_prefix: "sk-bf-abc", models: ["m1", "m2"], effective_status: "active",
    expires_at: "2026-12-27T00:00:00Z", reveals: { last_revealed_at: null, count_7d: 0 } });
  assert.equal(active.canReveal, true);
  assert.equal(active.kind, "默认 Key");
  assert.equal(active.prefix, "sk-bf-abc…");
  assert.equal(active.lastRevealed, "从未查看");
  const issuing = keyViewModel({ id: "g2", kind: "applied", key_prefix: null, effective_status: "issuing" });
  assert.equal(issuing.canReveal, false);
  assert.equal(issuing.canRefresh, true);
  const revoked = keyViewModel({ id: "g3", kind: "applied", key_prefix: "sk-bf-x", effective_status: "revoked", revoke_reason: "项目结束" });
  assert.equal(revoked.canReveal, false);
  assert.match(revoked.hint, /项目结束/);
});

test("reveal errors map to guidance; 429 tells how long to wait", () => {
  assert.equal(revealErrorMessage({ status: 429, retryAfter: 42 }), "查看过于频繁，请 42 秒后再试。");
  assert.equal(revealErrorMessage({ status: 429 }), "查看过于频繁，请稍后再试。");
  assert.match(revealErrorMessage({ status: 409 }), /不是有效状态/);
  assert.match(revealErrorMessage({ status: 502 }), /网关/);
  assert.match(revealErrorMessage({ status: 0, message: "请求超时，请稍后重试。" }), /超时/);
});

test("usage rows are per day with a usage ratio", () => {
  assert.deepEqual(usageRows([{ day: "2026-11-28", limit_micros: 25_000_000, settled_micros: 5_000_000, held_micros: 0 }]),
    [{ day: "2026-11-28", used: "$5.00", limit: "$25.00", pct: 20, held: "$0.00" }]);
});

function revealSetup(apiImpl) {
  let reloads = 0;
  const calls = [];
  const ctx = { api: (...a) => { calls.push(a); return apiImpl(...a); }, announce() {} };
  const p = revealFlow({ id: "g1" }, ctx, () => { reloads++; });
  const d = find(doc.body, (n) => n.tagName === "DIALOG");
  return { p, d, calls, reloads: () => reloads };
}

test("viewing a key shows it in the dialog only and wipes it on close", async () => {
  const s = revealSetup(async () => ({ grant_id: "g1", key: "sk-bf-SECRET", key_prefix: "sk-bf-SEC" }));
  await s.p;
  assert.deepEqual(s.calls[0], ["POST", "/grants/g1/reveal", undefined, { idempotent: false }], "no Idempotency-Key: plaintext never cached");
  const input = find(s.d, (n) => n.tagName === "INPUT");
  assert.equal(input.value, "sk-bf-SECRET");
  await click(button(s.d, "关闭"));
  assert.equal(input.value, "", "plaintext cleared");
  assert.equal(find(doc.body, (n) => n.tagName === "DIALOG"), null, "dialog removed from the page");
  assert.equal(s.reloads(), 1, "the list reloads to show the new reveal count");
});

test("a reveal that returns after the dialog was closed is discarded", async () => {
  let resolve;
  const s = revealSetup(() => new Promise((r) => { resolve = r; }));
  s.d.dispatch("cancel", { preventDefault() {} }); // Esc
  s.d.close();
  resolve({ key: "sk-bf-LATE" });
  await s.p;
  assert.equal(find(s.d, (n) => n.tagName === "INPUT"), null, "no input with the late plaintext");
  assert.doesNotMatch(s.d.textContent, /sk-bf-LATE/);
});

test("a rate-limited reveal shows the wait time", async () => {
  const s = revealSetup(async () => { throw Object.assign(new Error("x"), { status: 429, retryAfter: 30 }); });
  await s.p;
  assert.match(s.d.textContent, /30 秒后再试/);
  s.d.close();
});

test("the page renders quota, keys and usage from the three endpoints", async () => {
  const root = doc.createElement("div");
  const responses = {
    "/me/quota": { quota, timezone: "Asia/Shanghai", suspended: false },
    "/me/keys": { items: [{ id: "g1", kind: "default", key_prefix: "sk-bf-abc", models: ["m1"], effective_status: "active", expires_at: "2026-12-27T00:00:00Z", reveals: { count_7d: 2, last_revealed_at: "2026-11-28T01:00:00Z" } }], suspended: false },
    "/me/usage?days=14": { from: "2026-11-15", to: "2026-11-28", items: [{ day: "2026-11-28", limit_micros: 35_000_000, settled_micros: 20_000_000, held_micros: 1_500_000 }] },
  };
  await render(root, { api: async (_m, path) => responses[path], params: {}, me: { id: "alice" }, announce() {} });
  const text = root.textContent;
  assert.match(text, /今天已用 \$21\.50 \/ 上限 \$35\.00/);
  assert.match(text, /基础额度 \$25\.00 \+ 临时提额 \$10\.00/);
  assert.match(text, /（Asia\/Shanghai）/);
  assert.match(text, /近 7 天查看 2 次/);
  assert.ok(button(root, "查看 Key"));
  assert.ok(find(root, (n) => n.tagName === "A" && n.getAttribute("href") === "#/me/requests?new=quota_increase"));
  assert.ok(find(root, (n) => n.tagName === "A" && n.getAttribute("href") === "#/me/requests?new=new_key"));
});

test("a suspended employee sees why the keys do not work", async () => {
  const root = doc.createElement("div");
  await render(root, {
    api: async (_m, path) => (path === "/me/quota" ? { quota, suspended: true } : path === "/me/keys" ? { items: [], suspended: true } : { items: [], from: "", to: "" }),
    params: {}, me: { id: "alice" }, announce() {},
  });
  assert.match(root.textContent, /已被企业 AI 管理员停用/);
});
