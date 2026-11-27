// 回归：陈旧 token、同名 hash 登录、领取对话框关闭路径。
import test from "node:test";
import assert from "node:assert/strict";
import { installFakeDocument, walk } from "./fakedom.mjs";

const doc = installFakeDocument();
const realCreate = doc.createElement;
const mains = {};
doc.body = { appendChild(c) { this.last = c; return c; } };
doc.createElement = (tag) => {
  const e = realCreate(tag);
  // fakedom 的 textContent 只读，而视图会给 inlineError 赋值；这里补一个会替换子节点的 setter。
  const getter = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(Object.getPrototypeOf(e)), "textContent").get;
  Object.defineProperty(e, "textContent", {
    get: getter,
    set(v) { e.childNodes = []; if (v) e.appendChild(doc.createTextNode(v)); },
  });
  e.focus = () => {};
  e.select = () => {};
  if (tag === "dialog") {
    e.open = false;
    e.showModal = () => { e.open = true; };
    e.close = () => { e.open = false; (e.listeners.close || []).forEach((f) => f()); };
    e.remove = () => {};
  }
  return e;
};

const app = await import("../app.js"); // 此时 getElementById 返回 null，不会自动启动路由
const { revealFlow } = await import("../views/keys.js");

function find(root, pred) {
  let hit = null;
  walk(root, (n) => { if (!hit && n.nodeType === 1 && pred(n)) hit = n; });
  return hit;
}

function setupApp(status) {
  const store = new Map([["jev.principalToken", "stale"]]);
  globalThis.sessionStorage = { getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v), removeItem: (k) => store.delete(k) };
  globalThis.window = { dispatchEvent() {} };
  globalThis.fetch = async () => ({ status, ok: status < 400, statusText: "x", json: async () => ({}) });
  globalThis.location = { hash: "#/keys", replace() {} };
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
  setupApp(401);
  await app.route(); // 渲染登录页，ctx 通过表单提交触发 loggedIn
  let routed = 0;
  globalThis.fetch = async () => { routed++; return { status: 200, ok: true, json: async () => ({ id: "a", role: "engineer", name: "A" }) }; };
  const form = find(mains.main, (n) => n.tagName === "FORM");
  const input = find(form, (n) => n.tagName === "INPUT");
  input.value = "tok";
  globalThis.sessionStorage.setItem("jev.principalToken", "tok");
  await Promise.all((form.listeners.submit || []).map((f) => f({ preventDefault() {} })));
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(routed >= 2, "登录后应再次路由并请求 /me 或视图数据");
  assert.equal(find(mains.main, (n) => n.tagName === "FORM" && n.className === "card narrow"), null, "不应继续显示登录表单");
});

function revealSetup(apiImpl) {
  let reloads = 0;
  const ctx = { api: apiImpl, announce() {} };
  const p = revealFlow({ id: "g1" }, ctx, () => { reloads++; });
  const d = doc.body.last;
  const closeBtn = find(d, (n) => n.tagName === "BUTTON");
  const cancel = () => { const ev = { prevented: false, preventDefault() { this.prevented = true; } }; (d.listeners.cancel || []).forEach((f) => f(ev)); return ev.prevented; };
  return { p, d, closeBtn, cancel, reloads: () => reloads };
}

test("领取请求在途时关闭按钮禁用且 Esc 被拦截", async () => {
  let resolve;
  const s = revealSetup(() => new Promise((r) => { resolve = r; }));
  assert.equal(s.closeBtn.disabled, true);
  assert.equal(s.cancel(), true);
  resolve({ key: "sk-secret" });
  await s.p;
  assert.equal(s.closeBtn.disabled, false);
  assert.equal(s.cancel(), true, "明文展示后仍需通过关闭按钮退出");
  s.closeBtn.listeners.click[0]();
  assert.equal(s.reloads(), 1);
});

test("领取失败后 Esc 可关闭且会刷新列表", async () => {
  const s = revealSetup(async () => { throw Object.assign(new Error("x"), { status: 410 }); });
  await s.p;
  assert.equal(s.cancel(), false);
  s.d.close();
  assert.equal(s.reloads(), 1);
});
