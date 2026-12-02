// 审计（企业 AI 管理员 / 平台管理员，只读）。
import { h } from "../dom.js";
import { datetime, tzNote } from "../format.js";
import { t } from "../i18n.js";
import { badge, empty, field, page, pager, table, withStates } from "./common.js";

function objectTypes() {
  return [
    ["", t("全部", "All")],
    ["approval_request", t("审批申请", "Approval Request")],
    ["grant", "Key"],
    ["principal", t("人员", "Principal")],
    ["reconciliation_item", t("对账项", "Reconciliation Item")],
    ["support_escalation", t("转人工", "Support Escalation")],
    ["application", t("旧版 Key 申请（v0.2）", "Legacy Application (v0.2)")],
  ];
}

export async function render(root, ctx) {
  const body = page(root, t("审计", "Audit Log"), t("所有敏感动作都有审计记录；审计中不包含 Key 明文或其哈希。", "Append-only security audit trail across key reveals, revocations, approvals, and escalations (zero secrets or hashes logged)."));
  const objectType = h("select", null, objectTypes().map(([v, text]) => h("option", { value: v }, text)));
  const objectId = h("input", { type: "search", placeholder: t("对象 id", "Object ID") });
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (objectType.value) q.set("object_type", objectType.value);
      if (objectId.value.trim()) q.set("object_id", objectId.value.trim());
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/audit?" + q.toString());
      if (!data.items.length) return empty(t("没有审计记录。", "No audit entries found."));
      const rows = data.items.map((a) => [datetime(a.at), a.actor, a.action, a.object_type + " " + a.object_id,
        badge(a.result, a.result === "ok" ? "ok" : a.result === "denied" ? "warn" : "danger"),
        (a.before_state || "—") + " → " + (a.after_state || "—"), a.reason || "—"]);
      return h("div", null, table(t("审计记录", "Audit Events"), [t("时间", "Timestamp") + tzNote(), t("操作者", "Actor"), t("动作", "Action"), t("对象", "Target"), t("结果", "Result"), t("状态变化", "State Transition"), t("原因", "Reason")], rows), pager(data.next_cursor, load));
    });
  const form = h("form", { class: "toolbar" }, field(t("对象类型", "Target Type"), objectType), field(t("对象 id", "Target ID"), objectId), h("button", { type: "submit" }, t("查询", "Filter")));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    load();
  });
  body.append(form, list);
  await load();
}
