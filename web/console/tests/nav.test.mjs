// 导航由 /me 的能力集合生成（计划 003 的 U11）：每个角色看到的页面、首页、无权页面与非法 hash。
import test from "node:test";
import assert from "node:assert/strict";
import { findAll, installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const app = await import("../app.js"); // getElementById 返回 null，不会自动启动路由
const { navFor, homeFor, canOpen, parseHash } = app;

// 与 internal/controlplane/roles.go 的 capabilities() 一致（假定除企业管理层外都属于某个部门）。
const CAPS = {
  employee: ["personal"],
  team_lead: ["approve", "personal", "requests", "team_usage"],
  dept_head: ["approve", "personal", "requests", "team_usage"],
  executive: ["approve", "requests", "team_usage"],
  ai_admin: ["anomalies", "audit", "bifrost_logs", "key_admin", "personal", "reconcile", "requests", "support_ops"],
  developer: ["bifrost_logs", "dev_overview", "personal", "requests", "routing_detail"],
  finance: ["costs", "personal"],
  admin: ["anomalies", "audit", "bifrost_logs", "costs", "dev_overview", "key_admin", "personal", "reconcile", "requests", "routing_detail", "support_ops"],
};
const me = (role) => ({ id: role, role, capabilities: CAPS[role] });
const routes = (role) => {
  const n = navFor(me(role));
  return { work: n.work.map(([r]) => r), mine: n.mine.map(([r]) => r) };
};

test("employees only see their personal pages and land on 我的 AI", () => {
  assert.deepEqual(routes("employee"), { work: [], mine: ["me", "me/requests", "me/calls", "assistant"] });
  assert.equal(homeFor(me("employee")), "me");
  assert.equal(canOpen(me("employee"), "approvals"), false);
  assert.equal(canOpen(me("employee"), "dev"), false);
});

test("managers land on approvals and see team usage and scoped requests", () => {
  assert.deepEqual(routes("team_lead").work, ["approvals", "team-usage", "requests"]);
  assert.equal(homeFor(me("team_lead")), "approvals");
  assert.deepEqual(navFor(me("team_lead")).work.find(([r]) => r === "requests"), ["requests", "本团队请求"]);
  assert.deepEqual(navFor(me("dept_head")).work.find(([r]) => r === "requests"), ["requests", "本部门请求"]);
});

test("executives are not AI users: no personal pages", () => {
  assert.deepEqual(routes("executive"), { work: ["approvals", "team-usage", "requests"], mine: [] });
  assert.equal(homeFor(me("executive")), "approvals");
  assert.equal(canOpen(me("executive"), "me"), false);
});

test("the AI admin works on keys, anomalies, reconciliation, support and audit", () => {
  assert.deepEqual(routes("ai_admin").work, ["admin/keys", "admin/anomalies", "reconciliation", "admin/support", "audit", "requests"]);
  assert.equal(homeFor(me("ai_admin")), "admin/keys");
  assert.equal(canOpen(me("ai_admin"), "dev"), false, "routing internals stay with developers");
});

test("only developers and the platform admin see the developer overview", () => {
  assert.deepEqual(routes("developer").work, ["dev", "requests"]);
  assert.equal(homeFor(me("developer")), "dev");
  for (const role of ["employee", "team_lead", "dept_head", "executive", "ai_admin", "finance"]) {
    assert.equal(canOpen(me(role), "dev"), false, role);
  }
  assert.equal(canOpen(me("admin"), "dev"), true);
});

test("finance sees department costs; the platform admin sees every work page except approvals", () => {
  assert.deepEqual(routes("finance").work, ["costs"]);
  assert.equal(homeFor(me("finance")), "costs");
  assert.deepEqual(routes("admin").work, ["admin/keys", "admin/anomalies", "reconciliation", "admin/support", "audit", "dev", "requests", "costs"]);
  assert.equal(canOpen(me("admin"), "approvals"), false);
});

test("people without capabilities land on a page that explains why; nobody signed in lands on login", () => {
  assert.equal(homeFor({ capabilities: [] }), "welcome");
  assert.equal(canOpen({ capabilities: [] }, "welcome"), true);
  assert.equal(homeFor(null), "login");
});

test("parseHash never throws on malformed percent-encoding", () => {
  assert.deepEqual(parseHash("#/requests/abc%20d?x=1"), { parts: ["requests", "abc d"], params: { x: "1" } });
  assert.deepEqual(parseHash("#/requests/%E0%A4%A").parts, ["__invalid__"]);
  assert.deepEqual(parseHash("#/me/requests?new=quota_increase"), { parts: ["me", "requests"], params: { new: "quota_increase" } });
  assert.deepEqual(parseHash(""), { parts: [], params: {} });
});

// ---- 路由集成：页面不存在、无权查看 ----

const mains = {};
// setupApp 先用空 token 路由一次（模块里缓存的 /me 随之清空），再装好 token 与假的 fetch。
async function setupApp(hash, role) {
  const store = new Map();
  globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) };
  globalThis.window = { dispatchEvent() {} };
  globalThis.location = { hash, replace(h) { this.replaced = h; } };
  const calls = [];
  globalThis.fetch = async (url) => {
    calls.push(url);
    if (url.endsWith("/me")) return { status: 200, ok: true, json: async () => ({ ...me(role), name: role, timezone: "Asia/Shanghai" }) };
    return { status: 200, ok: true, json: async () => ({ items: [] }) };
  };
  for (const id of ["main", "nav", "who", "status", "page-title"]) mains[id] = doc.createElement("div");
  doc.getElementById = (id) => mains[id] || null;
  await app.route(); // 没有 token：渲染登录页并清空缓存的 /me
  store.set("jev.principalToken", "tok");
  calls.length = 0;
  return calls;
}

test("a malformed hash renders 页面不存在 instead of throwing", async () => {
  await setupApp("#/requests%E0%A4%A/x", "employee");
  await app.route();
  assert.match(mains.main.textContent, /页面不存在/);
});

test("an unknown page renders 页面不存在 with a link home", async () => {
  await setupApp("#/nope", "employee");
  await app.route();
  assert.match(mains.main.textContent, /页面不存在/);
  assert.match(mains.main.textContent, /返回首页/);
});

test("a page outside the capabilities renders 无权查看 without calling its API", async () => {
  const calls = await setupApp("#/admin/keys", "employee");
  await app.route();
  assert.match(mains.main.textContent, /无权查看/);
  assert.ok(!calls.some((u) => u.includes("/admin/keys")), "the view must not load");
  assert.doesNotMatch(mains.nav.textContent, /Key 分配/);
  assert.match(mains.nav.textContent, /我的 AI/);
});

test("the root hash redirects to the home page for the role", async () => {
  await setupApp("#/", "developer");
  await app.route();
  assert.equal(globalThis.location.replaced, "#/dev");
});

// 评审 #11：没有任何能力的人（例如失去部门的员工）不再被送回登录页，而是看到说明与退出入口。
test("a signed-in person without capabilities gets the explanation page with a way out", async () => {
  await setupApp("#/", "nobody");
  await app.route();
  assert.equal(globalThis.location.replaced, "#/welcome");
  globalThis.location.hash = "#/welcome";
  await app.route();
  assert.match(mains.main.textContent, /暂时没有可用的页面/);
  assert.match(mains.who.textContent, /退出/);
  assert.equal(mains.nav.textContent, "");
  // 无权页面的“返回首页”指向说明页，而不是登录页。
  globalThis.location.hash = "#/admin/keys";
  await app.route();
  assert.match(mains.main.textContent, /无权查看/);
  assert.ok(findAll(mains.main, (n) => n.tagName === "A").some((a) => a.getAttribute("href") === "#/welcome"));
});

test("people with pages are sent home from the explanation page", async () => {
  await setupApp("#/welcome", "finance");
  await app.route();
  assert.equal(globalThis.location.replaced, "#/costs");
});

// 评审 #14：路由切换时关闭打开的对话框（查看 Key 的明文不会留在下一个页面上）。
test("changing the route closes open dialogs", async () => {
  const { dialog } = await import("../views/common.js");
  await setupApp("#/me", "employee");
  await app.route();
  let wiped = false;
  const d = dialog("查看 Key", "sk-bf-secret");
  d.el.addEventListener("close", () => { wiped = true; });
  assert.equal(d.el.open, true);
  globalThis.location.hash = "#/me/requests";
  await app.route();
  assert.equal(d.el.open, false);
  assert.equal(wiped, true);
  assert.equal(d.el.parentNode, null);
});
