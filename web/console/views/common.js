// 视图共享部件：页面骨架、五种视图状态（加载中、空、错误、无权限、成功）、表格与对话框。
import { h, replace } from "../dom.js";

// page 渲染页面标题（路由切换后焦点移到 h1）并返回内容容器。
export function page(root, title, intro) {
  const body = h("div", { class: "page-body" });
  replace(root, h("h1", { tabindex: "-1", id: "page-title" }, title), intro ? h("p", { class: "intro" }, intro) : null, body);
  return body;
}

export function loading() {
  return h("p", { class: "state state-loading", role: "status" }, "加载中…");
}

export function empty(text) {
  return h("p", { class: "state state-empty" }, text);
}

export function forbidden() {
  return h("p", { class: "state state-forbidden", role: "alert" }, "你的角色无权查看此页面（403）。");
}

export function errorBox(err, retry) {
  return h("div", { class: "state state-error", role: "alert" },
    h("p", null, "加载失败：" + (err && err.message ? err.message : "未知错误")),
    retry ? h("button", { type: "button", on: { click: retry } }, "重试") : null);
}

// 每个容器最近一次加载的序号；乱序返回的旧响应据此丢弃。
const loadSeq = new WeakMap();

// swapContent 替换容器内容；若焦点原本在容器内且该节点被移除，则把焦点交给容器本身
// （容器不会被移除，tabindex=-1 使其可聚焦），避免键盘与读屏用户的焦点掉回 body。
function swapContent(container, node) {
  const active = document.activeElement;
  const hadFocus = Boolean(active) && active !== container && typeof container.contains === "function" && container.contains(active);
  replace(container, node);
  if (!hadFocus || document.contains(active)) return;
  container.setAttribute("tabindex", "-1");
  container.focus();
}

// withStates 运行 producer，并按结果切换加载中 / 成功 / 无权限 / 错误（带重试）状态。
// 同一容器并发加载时只呈现最新一次的结果。
export async function withStates(container, producer) {
  const seq = (loadSeq.get(container) || 0) + 1;
  loadSeq.set(container, seq);
  swapContent(container, loading());
  try {
    const node = await producer();
    if (loadSeq.get(container) !== seq) return;
    swapContent(container, node);
  } catch (err) {
    if (loadSeq.get(container) !== seq) return;
    if (err && err.status === 403) swapContent(container, forbidden());
    else swapContent(container, errorBox(err, () => withStates(container, producer)));
  }
}

// table 生成语义化表格（th scope），宽表格放进可横向滚动的容器。
export function table(caption, columns, rows) {
  return h("div", { class: "table-wrap", tabindex: "0", role: "region", "aria-label": caption },
    h("table", null,
      h("caption", null, caption),
      h("thead", null, h("tr", null, columns.map((c) => h("th", { scope: "col" }, c)))),
      h("tbody", null, rows.map((cells) => h("tr", null, cells.map((c, i) => (i === 0 ? h("th", { scope: "row" }, c) : h("td", null, c))))))));
}

export function badge(text, tone) {
  return h("span", { class: "badge badge-" + (tone || "muted") }, text);
}

export function field(labelText, control, hint) {
  const id = control.id || "f-" + Math.random().toString(36).slice(2, 9);
  control.id = id;
  return h("div", { class: "field" }, h("label", { for: id }, labelText), control, hint ? h("p", { class: "hint" }, hint) : null);
}

export function inlineError() {
  return h("p", { class: "inline-error", role: "alert" });
}

// dialog 打开模态对话框；返回 { el, close }。关闭时从 DOM 移除（领取的明文随之消失）。
export function dialog(title, ...content) {
  const el = h("dialog", { class: "dialog", "aria-labelledby": "dialog-title" }, h("h2", { id: "dialog-title" }, title), ...content);
  document.body.appendChild(el);
  const close = () => {
    if (el.open) el.close();
    el.remove();
  };
  el.addEventListener("close", () => el.remove());
  el.showModal();
  return { el, close };
}

// submitGuard 在提交期间禁用按钮，避免重复提交。
export async function submitGuard(button, fn) {
  if (button.disabled) return;
  button.disabled = true;
  try {
    await fn();
  } finally {
    button.disabled = false;
  }
}

export function pager(nextCursor, onNext) {
  if (!nextCursor) return null;
  return h("div", { class: "pager" }, h("button", { type: "button", on: { click: () => onNext(nextCursor) } }, "下一页"));
}
