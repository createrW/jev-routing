// “待审批”（部门经理）：批准或拒绝本部门的申请；可切换查看已处理的历史。
import { h } from "../dom.js";
import { label } from "../format.js";
import { applicationRow } from "./applications.js";
import { badge, dialog, empty, field, inlineError, page, pager, submitGuard, table, withStates } from "./common.js";

export async function render(root, ctx) {
  const body = page(root, "待审批", "审批本部门成员的 Key 申请。不能审批自己的申请；拒绝必须填写原因。");
  const filter = h("select", null, h("option", { value: "pending" }, "待审批"), h("option", { value: "" }, "全部（含已处理）"));
  const list = h("div");
  body.append(h("div", { class: "toolbar" }, field("筛选", filter)), list);
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (filter.value) q.set("status", filter.value);
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/applications?" + q.toString());
      if (!data.items.length) return empty(filter.value ? "没有待审批的申请。" : "没有申请记录。");
      const rows = data.items.map((a) => {
        const r = applicationRow(a);
        const own = a.applicant_id === ctx.me.id;
        const actions = a.status === "pending" && !own
          ? h("div", { class: "actions" },
            h("button", { type: "button", class: "primary", on: { click: () => decide(ctx, a, true, () => load()) } }, "批准"),
            h("button", { type: "button", class: "danger", on: { click: () => decide(ctx, a, false, () => load()) } }, "拒绝"))
          : h("span", { class: "hint" }, own && a.status === "pending" ? "不能审批自己的申请" : r.decision);
        return [a.applicant_id, r.models, r.budget + " / " + r.validity, h("span", { class: "pre" }, r.reason), badge(label("application", a.status), r.tone), actions];
      });
      return h("div", null, table("本部门申请", ["申请人", "模型", "预算上限 / 有效期", "理由", "状态", "操作"], rows), pager(data.next_cursor, load));
    });
  filter.addEventListener("change", () => load());
  await load();
}

function decide(ctx, app, approve, reload) {
  const text = h("textarea", { maxlength: "2000", rows: "3", required: !approve });
  const err = inlineError();
  const ok = h("button", { type: "button", class: approve ? "primary" : "danger" }, approve ? "确认批准" : "确认拒绝");
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog(approve ? "批准申请" : "拒绝申请",
    h("p", null, (approve ? "批准后机器人会立即签发受限 Key：" : "拒绝后申请人会看到原因：") + app.applicant_id + "，" + app.models.join("、")),
    field(approve ? "审批意见（可选）" : "拒绝原因（必填）", text), err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      const value = text.value.trim();
      if (!approve && !value) {
        err.textContent = "拒绝时必须填写原因。";
        text.focus();
        return;
      }
      try {
        if (approve) await ctx.api("POST", "/applications/" + app.id + "/approve", value ? { comment: value } : {});
        else await ctx.api("POST", "/applications/" + app.id + "/reject", { reason: value });
        d.close();
        ctx.announce(approve ? "已批准，Key 正在签发" : "已拒绝");
        reload();
      } catch (e) {
        err.textContent = e.status === 403 ? "你不能审批该申请。" : e.status === 409 ? "申请状态已变化：" + e.message : e.message;
      }
    }));
  text.focus();
}
