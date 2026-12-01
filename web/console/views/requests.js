// 请求列表：“我的请求”（mine=1，只看自己的）与按数据范围的“请求追踪”（本团队 / 本部门 / 全部）。
// 按 request id（响应头 x-jev-request-id）、决策与结算状态筛选；手动刷新，不自动轮询。
// 路由来源只对开发人员与平台管理员返回（KTD10）：没有该字段时不显示这一列。
import { h } from "../dom.js";
import { costText, datetime, duration, label, settlement, shortId, tzNote } from "../format.js";
import { badge, empty, field, page, pager, table, withStates } from "./common.js";

export function requestRow(t) {
  const s = settlement(t.settlement_state);
  const costUnknown = Boolean(t.cost_unknown);
  return {
    id: t.jev_request_id,
    receivedAt: datetime(t.received_at),
    who: t.principal_id || "—",
    route: t.route_source ? label("routeSource", t.route_source) : null,
    target: t.target_model || "—",
    served: t.served_model || "—",
    connectionId: t.connection_id || null,
    decision: t.decision === "rejected" ? "已拒绝：" + (t.reject_code || "—") : label("decision", t.decision),
    explanation: t.explanation ? t.explanation.title : "",
    latency: duration(t.latency_ms),
    cost: costText(t.cost_micros, costUnknown),
    costUnknown,
    settlement: t.decision === "rejected" ? { text: "未准入", tone: "muted" } : s,
  };
}

// listTitle 返回列表标题：mine=1 时是“我的请求”，否则按数据范围命名。
export function listTitle(ctx) {
  if (ctx.params && ctx.params.mine === "1") return "我的请求";
  return { team_lead: "本团队请求", dept_head: "本部门请求" }[ctx.me.role] || "请求追踪";
}

export async function render(root, ctx) {
  const mine = ctx.params && ctx.params.mine === "1";
  const title = listTitle(ctx);
  const body = page(root, title, "每个请求都可以按响应头 x-jev-request-id 追踪；“说明”列用白话解释结果。库中不保存 prompt 或输出内容。");
  const reqId = h("input", { type: "search", placeholder: "x-jev-request-id" });
  const decision = h("select", null, h("option", { value: "" }, "全部"), h("option", { value: "admitted" }, "已准入"), h("option", { value: "rejected" }, "已拒绝"));
  const state = h("select", null, h("option", { value: "" }, "全部"),
    ["settled", "usage_unknown", "provisional", "reconciled", "released", "held"].map((s) => h("option", { value: s }, settlement(s).text)));
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (mine) q.set("mine", "1");
      if (reqId.value.trim()) q.set("request_id", reqId.value.trim());
      if (decision.value) q.set("decision", decision.value);
      if (state.value) q.set("settlement_state", state.value);
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/requests?" + q.toString());
      if (!data.items.length) return empty("没有符合条件的请求。");
      const rows = data.items.map(requestRow);
      const showRoute = rows.some((r) => r.route !== null);
      const cols = ["Request ID", "时间" + tzNote(), ...(mine ? [] : ["员工"]), ...(showRoute ? ["路由来源"] : []), "目标模型", "实际模型", "决策", "说明", "耗时", "费用"];
      const cells = rows.map((r) => [
        h("a", { href: "#/requests/" + encodeURIComponent(r.id), class: "mono", title: r.id }, shortId(r.id)), r.receivedAt, ...(mine ? [] : [r.who]),
        ...(showRoute ? [r.route || "—"] : []), h("span", { class: "nowrap" }, r.target), h("span", { class: "nowrap" }, r.served), r.decision,
        h("span", { class: "nowrap" }, r.explanation || "—"), r.latency,
        h("span", { class: "nowrap" }, r.cost, " ", badge(r.settlement.text, r.settlement.tone))]);
      return h("div", null, table(title, cols, cells), pager(data.next_cursor, load));
    });
  const form = h("form", { class: "toolbar", role: "search" }, field("Request ID", reqId), field("决策", decision), field("结算状态", state),
    h("button", { type: "submit" }, "查询"), h("button", { type: "button", on: { click: () => load() } }, "刷新"));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    load();
  });
  body.append(form, list);
  await load();
}
