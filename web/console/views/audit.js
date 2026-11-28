// 审计（企业 AI 管理员 / 平台管理员，只读）。
import { h } from "../dom.js";
import { datetime, tzNote } from "../format.js";

const OBJECT_TYPES = [
  ["", "全部"],
  ["approval_request", "审批申请"],
  ["grant", "Key"],
  ["principal", "人员"],
  ["reconciliation_item", "对账项"],
  ["support_escalation", "转人工"],
  ["application", "旧版 Key 申请（v0.2）"],
];
import { badge, empty, field, page, pager, table, withStates } from "./common.js";

export async function render(root, ctx) {
  const body = page(root, "审计", "所有敏感动作都有审计记录；审计中不包含 Key 明文或其哈希。");
  const objectType = h("select", null, OBJECT_TYPES.map(([v, t]) => h("option", { value: v }, t)));
  const objectId = h("input", { type: "search", placeholder: "对象 id" });
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (objectType.value) q.set("object_type", objectType.value);
      if (objectId.value.trim()) q.set("object_id", objectId.value.trim());
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/audit?" + q.toString());
      if (!data.items.length) return empty("没有审计记录。");
      const rows = data.items.map((a) => [datetime(a.at), a.actor, a.action, a.object_type + " " + a.object_id,
        badge(a.result, a.result === "ok" ? "ok" : a.result === "denied" ? "warn" : "danger"),
        (a.before_state || "—") + " → " + (a.after_state || "—"), a.reason || "—"]);
      return h("div", null, table("审计记录", ["时间" + tzNote(), "操作者", "动作", "对象", "结果", "状态变化", "原因"], rows), pager(data.next_cursor, load));
    });
  const form = h("form", { class: "toolbar" }, field("对象类型", objectType), field("对象 id", objectId), h("button", { type: "submit" }, "查询"));
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    load();
  });
  body.append(form, list);
  await load();
}
