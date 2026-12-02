// 视图共享部件：页面骨架、五种视图状态（加载中、空、错误、无权限、成功）、表格与对话框。
import { h, replace } from "../dom.js";
import { t } from "../i18n.js";

// page 渲染页面标题（路由切换后焦点移到 h1）并返回内容容器。
export function page(root, title, intro) {
  const body = h("div", { class: "page-body" });
  replace(root, h("h1", { tabindex: "-1", id: "page-title" }, title), intro ? h("p", { class: "intro" }, intro) : null, body);
  return body;
}

export function loading() {
  return h("p", { class: "state state-loading", role: "status" }, t("加载中…", "Loading…"));
}

export function empty(text) {
  return h("p", { class: "state state-empty" }, text);
}

export function forbidden() {
  return h("p", { class: "state state-forbidden", role: "alert" }, t("你的角色无权查看此页面（403）。", "Your role is not permitted to view this page (403)."));
}

export function errorBox(err, retry) {
  return h("div", { class: "state state-error", role: "alert" },
    h("p", null, t("加载失败：", "Load failed: ") + (err && err.message ? err.message : t("未知错误", "Unknown error"))),
    retry ? h("button", { type: "button", on: { click: retry } }, t("重试", "Retry")) : null);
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

// 当前打开的对话框的关闭函数：路由切换与登录失效时由 closeAllDialogs 统一关闭（评审 #14）。
const openDialogs = new Set();

// dialog 打开模态对话框；返回 { el, close }。关闭时从 DOM 移除（查看 Key 的明文随之消失）。
export function dialog(title, ...content) {
  const el = h("dialog", { class: "dialog", "aria-labelledby": "dialog-title" }, h("h2", { id: "dialog-title" }, title), ...content);
  document.body.appendChild(el);
  const close = () => {
    openDialogs.delete(close);
    if (el.open) el.close();
    el.remove();
  };
  openDialogs.add(close);
  el.addEventListener("close", () => {
    openDialogs.delete(close);
    el.remove();
  });
  el.showModal();
  return { el, close };
}

// closeAllDialogs 关闭所有打开的对话框。对话框挂在 body 上、不随页面内容替换而消失：
// 浏览器后退或登录失效跳到登录页时，若不关闭，查看 Key 的明文与审批对话框会悬在新页面上。
// 关闭会触发各对话框自己的 close 处理（例如清除明文）。
export function closeAllDialogs() {
  for (const close of [...openDialogs]) close();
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
  return h("div", { class: "pager" }, h("button", { type: "button", on: { click: () => onNext(nextCursor) } }, t("下一页", "Next page")));
}

// kv 生成描述列表。
export function kv(pairs) {
  return h("dl", { class: "kv" }, pairs.filter(Boolean).map(([k, v]) => [h("dt", null, k), h("dd", null, v)]));
}

// widthClass 把百分比换成 5% 一档的宽度类（样式里的 w-0 … w-100）；控制台不写内联样式（CSP）。
export function widthClass(percent) {
  const p = Math.max(0, Math.min(100, Number(percent) || 0));
  return "w-" + Math.round(p / 5) * 5;
}

// toneFor 按使用率给出提示色：≥ 90% 危险，≥ 70% 警告。
export function toneFor(percent) {
  if (percent >= 90) return "danger";
  if (percent >= 70) return "warn";
  return "ok";
}

// progress 是带数字的进度条：bar 只作视觉提示（aria-hidden），数字写在旁边的文字里。
export function progress(percent, text, tone) {
  return h("div", { class: "progress" },
    h("div", { class: "progress-track", "aria-hidden": "true" }, h("div", { class: "progress-bar " + widthClass(percent) + " tone-" + (tone || toneFor(percent)) })),
    h("p", { class: "progress-text" }, text));
}

// section 返回带标题的分区与其内容容器（容器由 withStates 切换状态，标题保持不变）。
export function section(id, title, ...extra) {
  const box = h("div");
  const el = h("section", { "aria-labelledby": id }, h("h2", { id }, title), ...extra, box);
  return { el, box };
}

// countRows 把计数对象变成按数量降序的表格行。
export function countRows(obj, labelOf) {
  return Object.entries(obj || {})
    .sort((a, b) => b[1] - a[1] || String(a[0]).localeCompare(String(b[0])))
    .map(([k, v]) => [labelOf ? labelOf(k) : k || "—", String(v)]);
}

// steps 渲染审批申请每一级的进度（level 1 团队负责人、2 部门负责人、3 企业管理层）。
export function steps(req, levelName) {
  return h("ol", { class: "steps" }, (req.steps || []).map((s) => {
    let state = t("待处理", "Pending");
    let tone = "info";
    if (s.decision === "approved") {
      state = t("已通过", "Approved");
      tone = "ok";
    } else if (s.decision === "rejected") {
      state = t("已驳回", "Rejected");
      tone = "danger";
    } else if (req.status !== "pending") {
      state = t("未处理", "Skipped");
      tone = "muted";
    } else if (s.step_no !== req.current_step) {
      state = t("等待前一级", "Waiting previous tier");
      tone = "muted";
    }
    return h("li", null, levelName(s.level), " ", badge(state, tone),
      s.decided_by ? h("span", { class: "hint" }, " " + s.decided_by) : null,
      s.comment ? h("span", { class: "hint pre" }, t("：", ": ") + s.comment) : null);
  }));
}

// reasonDialog 打开“填写原因并确认”的对话框；onConfirm 抛出的错误显示在对话框里。返回对话框对象。
export function reasonDialog(title, warning, confirmText, onConfirm, opts = {}) {
  const reason = h("textarea", { required: opts.required !== false, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const confirm = h("button", { type: "button", class: opts.tone === "primary" ? "primary" : "danger" }, confirmText);
  const cancel = h("button", { type: "button" }, t("取消", "Cancel"));
  const extra = opts.extra || [];
  const d = dialog(title, h("p", null, warning), ...extra, field(opts.label || t("原因（必填）", "Reason (required)"), reason), err, h("div", { class: "dialog-actions" }, cancel, confirm));
  cancel.addEventListener("click", d.close);
  confirm.addEventListener("click", () =>
    submitGuard(confirm, async () => {
      const value = reason.value.trim();
      if (opts.required !== false && !value) {
        err.textContent = opts.emptyMessage || t("请填写原因。", "Please provide a reason.");
        reason.focus();
        return;
      }
      try {
        await onConfirm(value, d);
      } catch (e) {
        err.textContent = opts.errorText ? opts.errorText(e) : e.message;
      }
    }));
  reason.focus();
  return { ...d, reason, confirm, err };
}

// conflictText 把 409 映射为“状态已变化”的提示。
export function conflictText(e) {
  if (e && e.status === 409) return t("状态已变化（可能已被处理或撤回），已为你刷新：", "State changed (already decided or cancelled); list refreshed: ") + e.message;
  if (e && e.status === 403) return t("你的角色不能执行该操作。", "Your role cannot perform this action.");
  return e && e.message ? e.message : t("操作失败，请重试。", "Action failed; please retry.");
}
