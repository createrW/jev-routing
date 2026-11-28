// 回归：陈旧 token、同名 hash 登录、导航按能力生成。
import test from "node:test";
import assert from "node:assert/strict";
import { find, installRichDocument } from "./fakedom.mjs";

const doc = installRichDocument();
const mains = {};
const app = await import("../app.js"); // 此时 getElementById 返回 null，不会自动启动路由

function setupApp(status, hash = "#/me") {
  const store = new Map([["jev.principalToken", "stale"]]);
  globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) };
  globalThis.window = { dispatchEvent() {} };
  globalThis.fetch = async () => ({ status, ok: status < 400, statusText: "x", json: async () => ({}) });
  globalThis.location = { hash, replace() {} };
  for (const id of ["main", "nav", "who", "status", "page-title"]) mains[id] = doc.createElement("div");
  doc.getElementById = (id) => mains[id] || null;
  return store;
}

test("/me 401 时渲染登录页而不是停在加载中", async () => {
  const store = setupApp(401);
  await app.route();
  assert.equal(store.has("jev.principalToken"), false);
  assert.ok(find(mains.main, (n) => n.tagName === "FORM"), "应渲染登录表单");
  assert.match(mains.main.textContent, /登录已失效/);
});

test("在与首页同名的 hash 上登录成功后重新路由", async () => {
  setupApp(401, "#/me");
  await app.route(); // 渲染登录页，ctx 通过表单提交触发 loggedIn
  let routed = 0;
  globalThis.fetch = async (url) => {
    routed++;
    const body = url.endsWith("/me") ? { id: "alice", role: "employee", name: "Alice", capabilities: ["personal"], timezone: "Asia/Shanghai" } : { items: [] };
    return { status: 200, ok: true, json: async () => body };
  };
  const form = find(mains.main, (n) => n.tagName === "FORM");
  const input = find(form, (n) => n.tagName === "INPUT");
  input.value = "tok";
  globalThis.sessionStorage.setItem("jev.principalToken", "tok");
  await Promise.all((form.listeners.submit || []).map((f) => f({ preventDefault() {} })));
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(routed >= 2, "登录后应再次路由并请求 /me 或视图数据");
  assert.equal(find(mains.main, (n) => n.tagName === "FORM" && n.className === "card narrow"), null, "不应继续显示登录表单");
  assert.match(mains.nav.textContent, /我的 AI/);
  assert.match(mains.who.textContent, /Alice（员工）/);
});
