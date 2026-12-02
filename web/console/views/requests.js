// 请求列表：“我的请求”（mine=1，只看自己的）与按数据范围的“请求追踪”（本团队 / 本部门 / 全部）。
// 按 request id（响应头 x-jev-request-id）、决策与结算状态筛选；手动刷新，不自动轮询。
// 路由来源只对开发人员与平台管理员返回（KTD10）：没有该字段时不显示这一列。
import { h } from "../dom.js";
import { costText, datetime, duration, label, settlement, shortId, tzNote } from "../format.js";
import { t } from "../i18n.js";
import { badge, empty, field, page, pager, table, withStates } from "./common.js";

export function requestRow(tData) {
  const s = settlement(tData.settlement_state);
  const costUnknown = Boolean(tData.cost_unknown);
  return {
    id: tData.jev_request_id,
    receivedAt: datetime(tData.received_at),
    who: tData.principal_id || "—",
    route: tData.route_source ? label("routeSource", tData.route_source) : null,
    target: tData.target_model || "—",
    served: tData.served_model || "—",
    connectionId: tData.connection_id || null,
    decision: tData.decision === "rejected" ? t("已拒绝：", "Rejected: ") + (tData.reject_code || "—") : label("decision", tData.decision),
    explanation: tData.explanation ? tData.explanation.title : "",
    latency: duration(tData.latency_ms),
    cost: costText(tData.cost_micros, costUnknown),
    costUnknown,
    settlement: tData.decision === "rejected" ? { text: t("未准入", "Not Admitted"), tone: "muted" } : s,
  };
}

// listTitle 返回列表标题：mine=1 时是“我的请求”，否则按数据范围命名。
export function listTitle(ctx) {
  if (ctx.params && ctx.params.mine === "1") return t("我的请求", "My Calls");
  return {
    team_lead: t("本团队请求", "Team Traces"),
    dept_head: t("本部门请求", "Department Traces"),
  }[ctx.me.role] || t("请求追踪", "Request Traces");
}

export async function render(root, ctx) {
  const mine = ctx.params && ctx.params.mine === "1";
  const title = listTitle(ctx);
  const body = page(root, title, t("每个请求都可以按响应头 x-jev-request-id 追踪；“说明”列用白话解释结果。库中不保存 prompt 或输出内容。", "Every request correlates by x-jev-request-id with plain-language explanations. Prompts and completions are never persisted."));
  const reqId = h("input", { type: "search", placeholder: "x-jev-request-id" });
  const decision = h("select", null, h("option", { value: "" }, t("全部", "All")), h("option", { value: "admitted" }, t("已准入", "Admitted")), h("option", { value: "rejected" }, t("已拒绝", "Rejected")));
  const state = h("select", null, h("option", { value: "" }, t("全部", "All")),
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
      if (!data.items.length) return empty(t("没有符合条件的请求。", "No matching requests."));
      const rows = data.items.map(requestRow);
      const showRoute = rows.some((r) => r.route !== null);
      const cols = ["Request ID", t("时间", "Timestamp") + tzNote(), ...(mine ? [] : [t("员工", "Principal")]), ...(showRoute ? [t("路由来源", "Route Source")] : []), t("目标模型", "Target Model"), t("实际模型", "Served Model"), t("决策", "Decision"), t("说明", "Explanation"), t("耗时", "Latency"), t("费用", "Cost")];
      const cells = rows.map((r) => [
        h("a", { href: "#/requests/" + encodeURIComponent(r.id), class: "mono", title: r.id }, shortId(r.id)), r.receivedAt, ...(mine ? [] : [r.who]),
        ...(showRoute ? [r.route || "—"] : []), h("span", { class: "nowrap" }, r.target), h("span", { class: "nowrap" }, r.served), r.decision,
        h("span", { class: "nowrap" }, r.explanation || "—"), r.latency,
        h("span", { class: "nowrap" }, r.cost, " ", badge(r.settlement.text, r.settlement.tone))]);
      return h("div", null, table(title, cols, cells), pager(data.next_cursor, load));
    });
  const form = h("form", { class: "toolbar", role: "search" }, field("Request ID", reqId), field(t("决策", "Decision"), decision), field(t("结算状态", "Settlement"), state),
    h("button", { type: "submit" }, t("查询", "Filter")), h("button", { type: "button", on: { click: () => load() } }, t("刷新", "Refresh")));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    load();
  });
  body.append(form, list);
  await load();
}
