// Jev 控制台入口：hash 路由、按角色的导航与首页、焦点管理与状态播报（KTD14、U14）。
import { api, clearToken, getToken } from "./api.js";
import { h, replace } from "./dom.js";
import { label } from "./format.js";
import * as applications from "./views/applications.js";
import * as approvals from "./views/approvals.js";
import * as audit from "./views/audit.js";
import * as costs from "./views/costs.js";
import * as keys from "./views/keys.js";
import * as login from "./views/login.js";
import * as reconciliation from "./views/reconciliation.js";
import * as requestDetail from "./views/request-detail.js";
import * as requests from "./views/requests.js";

// 角色导航；第一项是该角色的首页。admin 看到全部页面，但不显示审批（A-1）。
export const NAV = {
  engineer: [["keys", "我的 Key"], ["applications", "我的申请"], ["requests", "我的请求"]],
  manager: [["approvals", "待审批"], ["requests", "本部门请求"], ["applications", "我的申请"], ["keys", "我的 Key"]],
  ops: [["requests", "请求追踪"], ["reconciliation", "对账"], ["keys", "Key 管理"], ["audit", "审计"]],
  finance: [["costs", "部门成本"]],
  admin: [["requests", "请求追踪"], ["reconciliation", "对账"], ["keys", "Key 管理"], ["audit", "审计"], ["costs", "部门成本"]],
};

const VIEWS = { keys, applications, approvals, requests, costs, reconciliation, audit };

export function homeFor(role) {
  const nav = NAV[role] || [];
  return nav.length ? nav[0][0] : "login";
}

let me = null;

function el(id) {
  return document.getElementById(id);
}

function announce(text) {
  const box = el("status");
  box.textContent = "";
  setTimeout(() => {
    box.textContent = text;
  }, 30);
}

function parseHash() {
  const raw = location.hash.replace(/^#\/?/, "");
  const [path, query] = raw.split("?");
  return { parts: (path || "").split("/").filter(Boolean), params: Object.fromEntries(new URLSearchParams(query || "")) };
}

function renderChrome(current) {
  const nav = el("nav");
  const who = el("who");
  if (!me) {
    replace(nav);
    replace(who);
    return;
  }
  replace(nav, h("ul", null, (NAV[me.role] || []).map(([route, text]) =>
    h("li", null, h("a", { href: "#/" + route, "aria-current": route === current ? "page" : false }, text)))));
  const logout = h("button", { type: "button", class: "link" }, "退出");
  logout.addEventListener("click", () => {
    clearToken();
    me = null;
    location.hash = "#/login";
  });
  replace(who, h("span", null, me.name || me.id, "（", label("role", me.role), me.department_name ? "，" + me.department_name : "", "）"), " ", logout);
}

function show(view, params, focusTitle) {
  const ctx = {
    me, api, params, announce,
    loggedIn: (who) => {
      me = who;
      const target = "#/" + homeFor(who.role);
      // 登录页停留在与首页同名的 hash 时，赋值不会触发 hashchange，需主动重新路由。
      if (location.hash === target) route();
      else location.hash = target;
    },
  };
  const done = view.render(el("main"), ctx);
  if (focusTitle) {
    const title = el("page-title");
    if (title) title.focus();
  }
  return done;
}

export async function route() {
  if (location.hash && !location.hash.startsWith("#/")) return; // 跳转链接等非路由 hash
  const { parts, params } = parseHash();
  if (!getToken()) {
    me = null;
    renderChrome();
    return show(login, params, false);
  }
  if (!me) {
    try {
      me = await api("GET", "/me");
    } catch (e) {
      if (e.status === 401) {
        // 陈旧 token：api() 已清除 token，但此时 me 为 null，unauthorized 监听器不会跳转，这里直接渲染登录页。
        me = null;
        renderChrome();
        return show(login, { ...params, reason: "expired" }, false);
      }
      replace(el("main"), h("p", { class: "state state-error", role: "alert" }, "无法连接控制面：" + e.message));
      return;
    }
  }
  const name = parts[0] || homeFor(me.role);
  if (name === "login" || !parts[0]) {
    // 已登录时访问登录页或根路径：规范化到该角色的首页（替换历史记录，hashchange 会再次路由）。
    location.replace("#/" + homeFor(me.role));
    return;
  }
  renderChrome(name);
  if (name === "requests" && parts[1]) return show(requestDetail, { id: decodeURIComponent(parts[1]) }, true);
  const view = VIEWS[name];
  if (!view) {
    replace(el("main"), h("h1", { tabindex: "-1", id: "page-title" }, "页面不存在"), h("p", null, h("a", { href: "#/" + homeFor(me.role) }, "返回首页")));
    el("page-title").focus();
    return;
  }
  return show(view, params, true);
}

if (typeof window !== "undefined" && typeof document !== "undefined" && document.getElementById("main")) {
  window.addEventListener("jev:unauthorized", () => {
    // 只有原本已登录时才视为“登录已失效”；登录页自己处理无效 token 的提示。
    const wasLoggedIn = me !== null;
    me = null;
    if (wasLoggedIn) location.hash = "#/login?reason=expired";
  });
  window.addEventListener("hashchange", route);
  route();
}
