// “异常请求”（企业 AI 管理员）：最近 N 天按类别计数，并列出最近的异常请求与白话解释（计划 003 的 U11，R19）。
// 用量未知的请求在“对账”页处理。
import { h } from "../dom.js";
import { datetime, shortId, tzNote } from "../format.js";
import { empty, field, page, section, table, withStates } from "./common.js";

// categoryRows 按服务端给出的顺序列出有计数的异常类别（不含 normal）。
export function categoryRows(data) {
  const order = data.order || Object.keys(data.counts || {});
  return order
    .filter((c) => c !== "normal")
    .map((c) => ({ category: c, title: (data.titles || {})[c] || c, count: Number((data.counts || {})[c]) || 0 }));
}

function node(data) {
  const cats = categoryRows(data);
  const total = cats.reduce((s, c) => s + c.count, 0);
  const recent = data.recent || [];
  return h("div", null,
    h("ul", { class: "stats" }, cats.map((c) =>
      h("li", { class: "stat" + (c.count ? "" : " stat-zero") }, h("span", { class: "stat-value" }, String(c.count)), h("span", { class: "stat-label" }, c.title)))),
    data.truncated ? h("p", { class: "warn-text" }, "候选请求超过扫描上限，计数只覆盖最近的一部分；请缩短时间范围。") : null,
    h("p", { class: "hint" }, "自 " + datetime(data.since) + tzNote() + " 起共 " + total + " 个异常请求；下表最多列出最近 50 个。",
      h("a", { href: "#/reconciliation" }, "用量未知的请求在对账页处理")),
    recent.length
      ? table("最近的异常请求", ["Request ID", "时间" + tzNote(), "员工", "类别", "说明", "模型"],
        recent.map((r) => [
          h("a", { href: "#/requests/" + encodeURIComponent(r.jev_request_id), class: "mono", title: r.jev_request_id }, shortId(r.jev_request_id)),
          datetime(r.received_at),
          r.principal_id || "—",
          h("span", { class: "nowrap" }, r.explanation ? r.explanation.title : "—"),
          h("span", { class: "pre" }, r.explanation ? r.explanation.text : "—"),
          (r.target_model || r.requested_model || "—") + (r.served_model && r.served_model !== r.target_model ? " → " + r.served_model : ""),
        ]))
      : empty("这段时间没有异常请求。"));
}

export async function render(root, ctx) {
  const body = page(root, "异常请求", "被拒绝、用 fallback 才完成、用量未知或临时结算、Jev 回退到静态规则等请求；每条都附有可以直接转述给员工的白话解释。");
  const days = h("select", null, [1, 7, 14, 30].map((d) => h("option", { value: String(d), selected: d === 7 }, "最近 " + d + " 天")));
  const out = section("anomaly-h", "概览");
  const load = () => withStates(out.box, async () => node(await ctx.api("GET", "/admin/anomalies?days=" + encodeURIComponent(days.value))));
  days.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, field("时间范围", days), h("button", { type: "button", on: { click: () => load() } }, "刷新")), out.el);
  await load();
}
