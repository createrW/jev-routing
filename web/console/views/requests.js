// 请求追踪列表：按 request id（响应头 x-jev-request-id）、决策与结算状态筛选；手动刷新，不自动轮询。
import { h } from "../dom.js";
import { datetime, duration, label, settlement, usd } from "../format.js";
import { badge, empty, field, page, pager, table, withStates } from "./common.js";

export function requestRow(t) {
  const s = settlement(t.settlement_state);
  return {
    id: t.jev_request_id,
    receivedAt: datetime(t.received_at),
    who: t.principal_id || "—",
    route: label("routeSource", t.route_source),
    target: t.target_model || "—",
    served: t.served_model || "—",
    decision: t.decision === "rejected" ? "已拒绝：" + (t.reject_code || "—") : label("decision", t.decision),
    latency: duration(t.latency_ms),
    cost: usd(t.cost_micros),
    settlement: t.decision === "rejected" ? { text: "未准入", tone: "muted" } : s,
  };
}

export async function render(root, ctx) {
  const title = { engineer: "我的请求", manager: "本部门请求" }[ctx.me.role] || "请求追踪";
  const body = page(root, title, "每个请求都可以按响应头 x-jev-request-id 追踪。库中不保存 prompt 或输出内容。");
  const reqId = h("input", { type: "search", placeholder: "x-jev-request-id" });
  const decision = h("select", null, h("option", { value: "" }, "全部"), h("option", { value: "admitted" }, "已准入"), h("option", { value: "rejected" }, "已拒绝"));
  const state = h("select", null, h("option", { value: "" }, "全部"),
    ["settled", "usage_unknown", "provisional", "reconciled", "released", "held"].map((s) => h("option", { value: s }, settlement(s).text)));
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (reqId.value.trim()) q.set("request_id", reqId.value.trim());
      if (decision.value) q.set("decision", decision.value);
      if (state.value) q.set("settlement_state", state.value);
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/requests?" + q.toString());
      if (!data.items.length) return empty("没有符合条件的请求。");
      const rows = data.items.map((t) => {
        const r = requestRow(t);
        return [h("a", { href: "#/requests/" + encodeURIComponent(r.id), class: "mono" }, r.id), r.receivedAt, r.who, r.route, r.target, r.served,
          r.decision, r.latency, h("span", null, r.cost, " ", badge(r.settlement.text, r.settlement.tone))];
      });
      return h("div", null, table(title, ["Request ID", "时间", "申请人", "路由来源", "目标模型", "实际模型", "决策", "耗时", "费用"], rows),
        pager(data.next_cursor, load));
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
