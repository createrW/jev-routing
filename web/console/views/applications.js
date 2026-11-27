// “我的申请”：提交新申请并查看状态（含拒绝原因）。
import { h } from "../dom.js";
import { datetime, label, usd, usdToMicros } from "../format.js";
import { badge, empty, field, inlineError, page, pager, submitGuard, table, withStates } from "./common.js";

const TONE = { pending: "info", approved: "ok", rejected: "danger", cancelled: "muted" };

// applicationRow 把申请转换为表格单元（纯数据，理由等字符串保持为文本）。
export function applicationRow(app) {
  const decision = app.decision
    ? (app.decision.decision === "rejected" ? "拒绝原因：" : "审批意见：") + (app.decision.comment || "—") + "（" + app.decision.approver_id + "）"
    : "—";
  return {
    id: app.id,
    models: app.models.join("、"),
    budget: usd(app.budget_micros),
    validity: Math.round(app.validity_seconds / 3600) + " 小时",
    policy: app.budget_policy === "reject" ? "预算不足时拒绝" : "预算不足时降档",
    reason: app.reason,
    status: label("application", app.status),
    tone: TONE[app.status] || "muted",
    decision,
    createdAt: datetime(app.created_at),
  };
}

export async function render(root, ctx) {
  const body = page(root, "我的申请", "申请调用模型的受限 Key。预算上限以美元计，用量（tokens）按模型单价折算为费用。");
  const formBox = h("section", { class: "card", "aria-labelledby": "new-app" }, h("h2", { id: "new-app" }, "提交新申请"));
  const listBox = h("section", { "aria-labelledby": "app-list" }, h("h2", { id: "app-list" }, "申请记录"));
  const list = h("div");
  listBox.appendChild(list);
  body.append(formBox, listBox);
  const loadList = (cursor) =>
    withStates(list, async () => {
      const data = await ctx.api("GET", "/applications" + (cursor ? "?cursor=" + encodeURIComponent(cursor) : ""));
      if (!data.items.length) return empty("还没有申请记录。");
      const rows = data.items.map((a) => {
        const r = applicationRow(a);
        return [r.createdAt, r.models, r.budget + " / " + r.validity, r.policy, h("span", { class: "pre" }, r.reason), badge(r.status, r.tone), r.decision];
      });
      return h("div", null, table("申请记录", ["提交时间", "模型", "预算上限 / 有效期", "预算策略", "理由", "状态", "审批"], rows), pager(data.next_cursor, loadList));
    });
  await renderForm(formBox, ctx, () => loadList());
  await loadList();
}

async function renderForm(box, ctx, onCreated) {
  let models = [];
  try {
    models = (await ctx.api("GET", "/models")).items;
  } catch (e) {
    box.appendChild(h("p", { class: "inline-error", role: "alert" }, "无法加载模型列表：" + e.message));
    return;
  }
  const checks = models.map((m) =>
    h("label", { class: "check" }, h("input", { type: "checkbox", value: m.id }), " ", m.id, "（", label("tier", m.tier), "，输入 ",
      usd(m.input_micro_usd_per_mtok), " / 输出 ", usd(m.output_micro_usd_per_mtok), " 每百万 tokens）"));
  const budget = h("input", { type: "text", inputmode: "decimal", value: "2.00", required: true });
  const days = h("input", { type: "number", min: "1", max: "30", value: "7", required: true });
  const policy = h("select", null, h("option", { value: "downgrade" }, "预算不足时降到更便宜的档位"), h("option", { value: "reject" }, "预算不足时直接拒绝"));
  const reason = h("textarea", { maxlength: "2000", rows: "3", required: true });
  const err = inlineError();
  const submit = h("button", { type: "submit", class: "primary" }, "提交申请");
  const form = h("form", { novalidate: true },
    h("fieldset", null, h("legend", null, "模型范围"), checks),
    field("预算上限（USD）", budget, "该 Key 可产生的费用上限"),
    field("有效期（天）", days),
    field("预算策略", policy),
    field("申请理由（最多 2000 字）", reason),
    err, submit);
  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    submitGuard(submit, async () => {
      err.textContent = "";
      const selected = checks.map((c) => c.querySelector("input")).filter((i) => i.checked).map((i) => i.value);
      let micros;
      try {
        micros = usdToMicros(budget.value);
      } catch (e) {
        err.textContent = e.message;
        return;
      }
      if (!selected.length) {
        err.textContent = "请至少选择一个模型。";
        return;
      }
      if (!reason.value.trim()) {
        err.textContent = "请填写申请理由。";
        return;
      }
      try {
        await ctx.api("POST", "/applications", {
          models: selected, budget_micros: micros, validity_seconds: Number(days.value) * 86400,
          budget_policy: policy.value, reason: reason.value.trim(),
        });
        reason.value = "";
        ctx.announce("申请已提交，等待部门经理审批");
        onCreated();
      } catch (e) {
        err.textContent = e.status === 403 ? "你的角色不能提交申请。" : e.message;
      }
    });
  });
  box.appendChild(form);
}
