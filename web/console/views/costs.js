// 部门成本（财务 / 管理员）：已结算、临时结算（估算）、调整、超支与在途冻结分列。
import { h } from "../dom.js";
import { usd } from "../format.js";
import { badge, empty, field, page, table, withStates } from "./common.js";

// monthRange 返回 YYYY-MM 对应的 UTC 期间。
export function monthRange(ym) {
  const m = /^(\d{4})-(\d{2})$/.exec(ym || "");
  if (!m) return null;
  const from = new Date(Date.UTC(Number(m[1]), Number(m[2]) - 1, 1));
  const to = new Date(Date.UTC(Number(m[1]), Number(m[2]), 1));
  return { from: from.toISOString().replace(".000Z", "Z"), to: to.toISOString().replace(".000Z", "Z") };
}

export function costRow(r) {
  return [
    r.department_name || r.department_id,
    usd(r.settled_micros),
    h("span", null, usd(r.provisional_micros), r.provisional_micros ? badge("估算", "warn") : null),
    usd(r.adjusted_micros),
    h("strong", null, usd(r.total_micros)),
    r.excess_micros ? h("span", null, usd(r.excess_micros), badge("超支", "danger")) : usd(0),
    r.in_flight_held_micros ? h("span", null, usd(r.in_flight_held_micros), badge("在途冻结", "info")) : usd(0),
    String(r.requests_admitted) + " / " + String(r.requests_rejected),
    String(r.requests_usage_unknown),
    usd(r.routing_cost_micros),
  ];
}

export async function render(root, ctx) {
  const body = page(root, "部门成本", "按请求准入时间（UTC）归属期间；合计 = 已结算 + 临时结算 + 调整。在途冻结与平台承担的 Jev 路由费用单列，不计入合计。");
  const now = new Date();
  const month = h("input", { type: "month", value: `${now.getUTCFullYear()}-${String(now.getUTCMonth() + 1).padStart(2, "0")}` });
  const out = h("div");
  const load = () =>
    withStates(out, async () => {
      const range = monthRange(month.value);
      const q = range ? "?from=" + encodeURIComponent(range.from) + "&to=" + encodeURIComponent(range.to) : "";
      const data = await ctx.api("GET", "/costs/departments" + q);
      if (!data.departments.length) return empty("该期间没有部门数据。");
      const cols = ["部门", "已结算", "临时结算", "调整", "合计", "其中超支", "在途冻结", "准入 / 拒绝", "usage 未知", "路由费用（平台）"];
      return h("div", null,
        table("部门成本 " + data.period.from + " 至 " + data.period.to, cols, [...data.departments.map(costRow), costRow(data.totals)]),
        h("ul", { class: "notes" }, data.notes.map((n) => h("li", null, n))));
    });
  const form = h("form", { class: "toolbar" }, field("月份（UTC）", month), h("button", { type: "submit" }, "查询"));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    load();
  });
  body.append(form, out);
  await load();
}
