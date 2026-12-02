// Jev 控制台入口：hash 路由、按能力集合生成的导航与首页、焦点管理与状态播报（计划 003 的 KTD3、U11）。
// 导航不写死角色名：/me 返回的能力集合决定显示哪些页面；服务端仍按路由声明的角色做默认拒绝。
import { api, clearToken, getToken } from "./api.js";
import { h, replace } from "./dom.js";
import { label, setTimeZone } from "./format.js";
import { getLang, isEn, setLang, syncLangFromLocation, t } from "./i18n.js";
import * as adminKeys from "./views/admin-keys.js";
import * as anomalies from "./views/anomalies.js";
import * as approvals from "./views/approvals.js";
import * as audit from "./views/audit.js";
import * as connections from "./views/connections.js";
import * as costs from "./views/costs.js";
import * as devOverview from "./views/dev-overview.js";
import * as login from "./views/login.js";
import * as myAI from "./views/my-ai.js";
import * as myRequests from "./views/my-requests.js";
import * as playground from "./views/playground.js";
import * as reconciliation from "./views/reconciliation.js";
import * as requestDetail from "./views/request-detail.js";
import * as requests from "./views/requests.js";
import * as supportAdmin from "./views/support-admin.js";
import * as support from "./views/support.js";
import * as teamUsage from "./views/team-usage.js";
import * as welcome from "./views/welcome.js";
import { closeAllDialogs } from "./views/common.js";

// 个人页面（AI 用户，能力 personal）。
export const PERSONAL = [
  ["me", "我的 AI"],
  ["me/requests", "我的申请"],
  ["me/calls", "我的请求"],
  ["assistant", "智能助手"],
];

// 角色页面：[能力, 路由, 标题]；顺序决定导航与首页（第一项是首页）。
export const ROLE_PAGES = [
  ["approve", "approvals", "审批"],
  ["team_usage", "team-usage", "团队用量"],
  ["key_admin", "admin/keys", "Key 分配"],
  ["anomalies", "admin/anomalies", "异常请求"],
  ["reconcile", "reconciliation", "对账"],
  ["support_ops", "admin/support", "智能问答"],
  ["audit", "audit", "审计"],
  ["dev_overview", "dev", "开发者看板"],
  ["requests", "requests", "请求追踪"],
  ["costs", "costs", "部门成本"],
];

const VIEWS = {
  me: myAI,
  "me/requests": myRequests,
  "me/calls": requests,
  "me/connections": connections,
  "me/playground": playground,
  assistant: support,
  approvals,
  "team-usage": teamUsage,
  "admin/keys": adminKeys,
  "admin/anomalies": anomalies,
  reconciliation,
  "admin/support": supportAdmin,
  audit,
  dev: devOverview,
  requests,
  costs,
  welcome,
};

// 每个路由需要的能力（其余路由只要求登录）。
const REQUIRES = Object.fromEntries([...PERSONAL.map(([r]) => [r, "personal"]), ...ROLE_PAGES.map(([cap, r]) => [r, cap])]);

const TITLES_EN = {
  me: "My AI",
  "me/requests": "My Requests",
  "me/calls": "My Calls",
  "me/connections": "Connections",
  "me/playground": "Playground",
  assistant: "Assistant",
  approvals: "Approvals",
  "team-usage": "Team Usage",
  "admin/keys": "Key Management",
  "admin/anomalies": "Anomalies",
  reconciliation: "Reconciliation",
  "admin/support": "Support Ops",
  audit: "Audit",
  dev: "Dev Overview",
  requests: "Request Traces",
  costs: "Dept Costs",
};

// requestsTitle 按数据范围给“请求追踪”起名。
export function requestsTitle(me) {
  if (isEn()) {
    if (!me) return "Request Traces";
    return { team_lead: "Team Traces", dept_head: "Dept Traces" }[me.role] || "Request Traces";
  }
  if (!me) return "请求追踪";
  return { team_lead: "本团队请求", dept_head: "本部门请求" }[me.role] || "请求追踪";
}

// navFor 由 /me 生成导航分组（纯函数）：角色页面在前，个人页面居中，BYOK 路由在后（有能力集合时显示）。
export function navFor(me) {
  const caps = new Set((me && me.capabilities) || []);
  const titleOf = (route, zh) => (isEn() ? (TITLES_EN[route] || zh) : zh);
  const work = ROLE_PAGES.filter(([cap]) => caps.has(cap)).map(([, route, title]) => [route, route === "requests" ? requestsTitle(me) : titleOf(route, title)]);
  const mine = caps.has("personal") ? PERSONAL.map(([route, title]) => [route, titleOf(route, title)]) : [];
  const byok = (me && me.capabilities && me.capabilities.length > 0) ? [["me/connections", titleOf("me/connections", "模型连接")], ["me/playground", titleOf("me/playground", "在线调用")]] : [];
  return { work, mine, byok };
}

// homeFor 返回首页：角色页面的第一项；只有个人页面时为“我的 AI”；未登录为登录页；
// 已登录但没有任何页面时为说明页 welcome（不能是登录页：已登录的人访问登录页会被规范化回首页，形成死循环）。
export function homeFor(me) {
  if (!me) return "login";
  const nav = navFor(me);
  if (nav.work.length) return nav.work[0][0];
  if (nav.mine.length) return nav.mine[0][0];
  return "welcome";
}

// canOpen 报告当前人员能否打开某个路由（前端只用来决定显示什么，权限以服务端为准）。
export function canOpen(me, route) {
  const need = REQUIRES[route];
  if (!need) return true;
  return new Set((me && me.capabilities) || []).has(need);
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

// parseHash 解析“#/a/b?x=1”。非法的百分号编码不抛错，整体视为不存在的页面。
export function parseHash(hash) {
  const raw = String(hash || "").replace(/^#\/?/, "");
  const [path, query] = raw.split("?");
  let parts;
  try {
    parts = (path || "").split("/").filter(Boolean).map((p) => decodeURIComponent(p));
  } catch {
    return { parts: ["__invalid__"], params: {} };
  }
  let params = {};
  try {
    params = Object.fromEntries(new URLSearchParams(query || ""));
  } catch {
    params = {};
  }
  return { parts, params };
}

function navList(items, current, labelText) {
  if (!items.length) return null;
  return h("ul", { "aria-label": labelText }, items.map(([route, text]) =>
    h("li", null, h("a", { href: "#/" + route, "aria-current": route === current ? "page" : false }, text))));
}

function syncDocumentLocale() {
  if (typeof document === "undefined") return;
  const en = isEn();
  if (document.documentElement) document.documentElement.lang = en ? "en" : "zh-CN";
  if ("title" in document) document.title = en ? "Jev Console" : "Jev 控制台";
  if (typeof document.querySelector === "function") {
    const brand = document.querySelector(".brand");
    if (brand) brand.textContent = en ? "Jev Console" : "Jev 控制台";
    const skip = document.querySelector(".skip");
    if (skip) skip.textContent = en ? "Skip to content" : "跳到主要内容";
  }
}

function renderChrome(current) {
  syncDocumentLocale();
  const nav = el("nav");
  const who = el("who");
  if (!me) {
    replace(nav);
    replace(who);
    return;
  }
  const groups = navFor(me);
  const hasBeforeByok = groups.work.length || groups.mine.length;
  replace(nav,
    navList(groups.work, current, t("工作", "Workspace")),
    groups.work.length && groups.mine.length ? h("span", { class: "nav-sep", "aria-hidden": "true" }) : null,
    navList(groups.mine, current, t("我的", "Personal")),
    hasBeforeByok && groups.byok.length ? h("span", { class: "nav-sep", "aria-hidden": "true" }) : null,
    navList(groups.byok, current, t("BYOK 路由", "BYOK Routing")));
  const langBtn = h("button", { type: "button", class: "link", on: {
    click: () => {
      setLang(isEn() ? "zh-CN" : "en");
      route();
    },
  } }, isEn() ? "Lang: EN" : "EN");
  const logout = h("button", { type: "button", class: "link" }, t("退出", "Sign out"));
  logout.addEventListener("click", () => {
    clearToken();
    me = null;
    location.hash = "#/login";
  });
  const where = [me.department_name, me.team_name].filter(Boolean).join(" · ");
  // 部门与团队在窄屏上隐藏（样式里的 .who-org），避免页眉折成两行；完整信息放在 title 里。
  const sep = isEn() ? ", " : "，";
  const openP = isEn() ? " (" : "（";
  const closeP = isEn() ? ")" : "）";
  replace(who,
    h("span", { title: where || null }, me.name || me.id, openP, label("role", me.role),
      where ? h("span", { class: "who-org" }, sep + where) : null, closeP),
    " ", langBtn, " ", logout);
}

function show(view, params, focusTitle) {
  const ctx = {
    me, api, params, announce,
    loggedIn: (who) => {
      me = who;
      setTimeZone(who.timezone);
      const target = "#/" + homeFor(who);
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

function notFound() {
  replace(el("main"), h("h1", { tabindex: "-1", id: "page-title" }, t("页面不存在", "Page Not Found")), h("p", null, h("a", { href: "#/" + homeFor(me) }, t("返回首页", "Back to Home"))));
  el("page-title").focus();
}

export async function route() {
  if (typeof location !== "undefined") syncLangFromLocation(location);
  if (location.hash && !location.hash.startsWith("#/")) return; // 跳转链接等非路由 hash
  closeAllDialogs(); // 对话框不跟着离开的页面留下来（评审 #14）
  const { parts, params } = parseHash(location.hash);
  if (!getToken()) {
    me = null;
    renderChrome();
    return show(login, params, false);
  }
  if (!me) {
    try {
      me = await api("GET", "/me");
      setTimeZone(me.timezone);
    } catch (e) {
      if (e.status === 401) {
        // 陈旧 token：api() 已清除 token，但此时 me 为 null，unauthorized 监听器不会跳转，这里直接渲染登录页。
        me = null;
        renderChrome();
        return show(login, { ...params, reason: "expired" }, false);
      }
      replace(el("main"), h("p", { class: "state state-error", role: "alert" }, t("无法连接控制面：", "Unable to reach control plane: ") + e.message));
      return;
    }
  }
  if (!parts.length || parts[0] === "login") {
    // 已登录时访问登录页或根路径：规范化到首页（替换历史记录，hashchange 会再次路由）。
    location.replace("#/" + homeFor(me));
    return;
  }
  if (parts[0] === "requests" && parts[1]) {
    // 没有“请求追踪”页面的员工从“我的请求”进入详情，导航高亮跟随入口。
    renderChrome(canOpen(me, "requests") ? "requests" : "me/calls");
    return show(requestDetail, { ...params, id: parts[1] }, true);
  }
  const name = parts.join("/");
  if (name === "welcome" && homeFor(me) !== "welcome") {
    // 说明页只给没有任何页面的人；其他人去自己的首页。
    location.replace("#/" + homeFor(me));
    return;
  }
  renderChrome(name);
  const view = VIEWS[name];
  if (!view) return notFound();
  if (!canOpen(me, name)) {
    replace(el("main"), h("h1", { tabindex: "-1", id: "page-title" }, t("无权查看", "Access Denied")),
      h("p", { class: "state state-forbidden", role: "alert" }, t("你的角色无权查看此页面。", "Your role does not have permission to view this page.")), h("p", null, h("a", { href: "#/" + homeFor(me) }, t("返回首页", "Back to Home"))));
    el("page-title").focus();
    return;
  }
  const viewParams = name === "me/calls" ? { ...params, mine: "1" } : params;
  return show(view, viewParams, true);
}

export { getLang };

if (typeof window !== "undefined" && typeof document !== "undefined" && document.getElementById("main")) {
  window.addEventListener("jev:unauthorized", () => {
    closeAllDialogs(); // 登录失效时先关掉对话框（含查看 Key 的明文），再跳登录页
    // 只有原本已登录时才视为“登录已失效”；登录页自己处理无效 token 的提示。
    const wasLoggedIn = me !== null;
    me = null;
    if (wasLoggedIn) location.hash = "#/login?reason=expired";
  });
  window.addEventListener("hashchange", route);
  route();
}
