// “我的申请”：申请临时提额或新 Key，查看每一级的审批进度，撤回审批中的申请（计划 003 的 U11，R10–R15）。
import { submitIntent } from "../api.js";
import { h } from "../dom.js";
import { datetime, label, tzNote, usd, usdToMicros } from "../format.js";
import { badge, conflictText, dialog, empty, field, inlineError, page, steps, submitGuard, table, withStates } from "./common.js";

// positiveInt 解析正整数输入（天数），不合法时抛出带说明的错误。
function positiveInt(text, what) {
  const s = String(text ?? "").trim();
  if (!/^\d{1,4}$/.test(s) || Number(s) < 1) throw new Error(what + "必须是正整数");
  return Number(s);
}

// quotaPayload 校验并生成提额申请的载荷（纯函数）。天数上限由服务端按企业配置校验。
export function quotaPayload(amountText, daysText) {
  const micros = usdToMicros(amountText);
  if (micros <= 0) throw new Error("每天增加的金额必须大于 0");
  return { extra_micros_per_day: micros, days: positiveInt(daysText, "持续天数") };
}

// newKeyPayload 校验并生成新 Key 申请的载荷（纯函数）。
export function newKeyPayload(models, validityText, policy, purpose) {
  if (!models.length) throw new Error("请至少选择一个模型");
  if (policy !== "downgrade" && policy !== "reject") throw new Error("请选择额度不足时的处理方式");
  const p = String(purpose ?? "").trim();
  if (!p) throw new Error("请填写用途");
  return { models: [...models], validity_days: positiveInt(validityText, "有效期"), budget_policy: policy, purpose: p };
}

// requestSummary 返回申请内容的一句话说明（纯函数）。
export function requestSummary(req) {
  const p = req.payload || {};
  if (req.kind === "quota_increase") {
    return "每天增加 " + usd(p.extra_micros_per_day) + "，共 " + p.days + " 天（合计 " + usd(req.amount_micros) + "）";
  }
  if (req.kind === "new_key") {
    return "新 Key：" + (p.models || []).join("、") + "，有效期 " + p.validity_days + " 天，额度不足时" +
      (p.budget_policy === "reject" ? "直接拒绝" : "降到更便宜的模型") + (p.purpose ? "；用途：" + p.purpose : "");
  }
  return String(req.kind || "—");
}

// resultText 返回已通过申请的生效结果。
export function resultText(req) {
  if (req.status !== "approved") return "";
  const r = req.result || {};
  if (req.kind === "quota_increase") return r.start_day ? "已生效：" + r.start_day + " 至 " + r.end_day + "，到期自动恢复" : "已生效";
  if (req.kind === "new_key") return "Key 已签发，可在“我的 AI”中查看";
  return "";
}

export function statusTone(status) {
  return { pending: "info", approved: "ok", rejected: "danger", cancelled: "muted" }[status] || "muted";
}

export function levelName(level) {
  return label("level", level);
}

// waitingText 说明申请当前停在哪一级。step_no 与 current_step 从 0 开始，显示时加 1。
export function waitingText(req) {
  if (req.status !== "pending") return "";
  const cur = (req.steps || []).find((s) => s.step_no === req.current_step);
  return cur ? "等待" + levelName(cur.level) + "审批（第 " + (req.current_step + 1) + " / " + req.total_steps + " 级）" : "审批中";
}

// submitErrorText 把提交失败映射为提示文案。
export function submitErrorText(e) {
  if (!e) return "";
  switch (e.code) {
    case "quota_extra_limit":
      return "超过每天临时提额的合计上限（已生效与审批中的提额都会计入）：" + e.message;
    case "no_approver":
      return "目前没有可以审批这个申请的人，请联系企业 AI 管理员。";
    case "too_many_pending":
      return "审批中的申请太多，请等已有申请处理完或先撤回一些。";
    case "not_ai_user":
      return "只有属于某个部门的员工才能提交申请。";
    case "invalid_request":
      return "申请内容不符合要求：" + e.message;
    default:
      return e.message || "提交失败，请重试。";
  }
}

function submittedText(res) {
  if (res && res.status === "approved") return "申请已通过并生效";
  return "已提交，" + (waitingText(res) || "等待审批");
}

// submit 提交申请；keyFor 来自对话框创建时的 submitIntent，内容不变的重试复用同一个幂等键。
async function submit(ctx, kind, payload, reason, d, err, reload, keyFor) {
  try {
    const body = { kind, payload, reason };
    const res = await ctx.api("POST", "/approval-requests", body, { idempotencyKey: keyFor(body) });
    d.close();
    ctx.announce(submittedText(res));
    reload();
  } catch (e) {
    err.textContent = submitErrorText(e);
  }
}

export function quotaForm(ctx, reload) {
  const amount = h("input", { type: "text", inputmode: "decimal", required: true, placeholder: "例如 10" });
  const days = h("input", { type: "number", min: "1", step: "1", value: "7", required: true });
  const reason = h("textarea", { required: true, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, "提交申请");
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog("申请临时提额",
    h("p", null, "全部审批通过后从当天起生效，到期自动恢复为基础额度。金额越大，需要的审批层级越多。"),
    field("每天增加（美元）", amount), field("持续天数", days, "超过企业允许的最长天数时会提示"),
    field("理由（必填）", reason, "审批人会看到理由和你近 7 天的用量"), err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  const keyFor = submitIntent();
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      let payload;
      try {
        payload = quotaPayload(amount.value, days.value);
      } catch (e) {
        err.textContent = e.message;
        return;
      }
      if (!reason.value.trim()) {
        err.textContent = "请填写理由。";
        reason.focus();
        return;
      }
      await submit(ctx, "quota_increase", payload, reason.value.trim(), d, err, reload, keyFor);
    }));
  amount.focus();
  return d;
}

export function newKeyForm(ctx, reload) {
  const models = h("fieldset", null, h("legend", null, "模型范围"), h("p", { class: "hint" }, "加载模型列表…"));
  const validity = h("input", { type: "number", min: "1", step: "1", value: "30", required: true });
  const policy = h("select", null, h("option", { value: "downgrade" }, "额度不足时降到更便宜的模型"), h("option", { value: "reject" }, "额度不足时直接拒绝"));
  const purpose = h("input", { type: "text", maxlength: "200", required: true, placeholder: "例如：客服机器人项目" });
  const reason = h("textarea", { required: true, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, "提交申请");
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog("申请新 Key",
    h("p", null, "新 Key 和默认 Key 共用你每天的额度；审批通过后自动签发，可在“我的 AI”中查看。"),
    models, field("有效期（天）", validity), field("额度不足时", policy), field("用途（必填）", purpose), field("理由（必填）", reason),
    err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  const boxes = [];
  const keyFor = submitIntent();
  ctx.api("GET", "/models").then((data) => {
    while (models.childNodes.length > 1) models.removeChild(models.childNodes[1]);
    for (const m of data.items || []) {
      const box = h("input", { type: "checkbox", value: m.id });
      boxes.push(box);
      models.appendChild(h("label", { class: "check" }, box, " " + m.id + "（" + label("tier", m.tier) + "）"));
    }
    if (!boxes.length) models.appendChild(h("p", { class: "hint" }, "没有可用的模型。"));
  }).catch((e) => {
    err.textContent = "无法加载模型列表：" + e.message;
  });
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      let payload;
      try {
        payload = newKeyPayload(boxes.filter((b) => b.checked).map((b) => b.value), validity.value, policy.value, purpose.value);
      } catch (e) {
        err.textContent = e.message;
        return;
      }
      if (!reason.value.trim()) {
        err.textContent = "请填写理由。";
        reason.focus();
        return;
      }
      await submit(ctx, "new_key", payload, reason.value.trim(), d, err, reload, keyFor);
    }));
  return d;
}

function cancelFlow(ctx, req, reload) {
  const err = inlineError();
  const ok = h("button", { type: "button", class: "danger" }, "确认撤回");
  const back = h("button", { type: "button" }, "取消");
  const d = dialog("撤回申请", h("p", null, requestSummary(req)), h("p", null, "撤回后申请结束；需要时可以重新提交。"), err,
    h("div", { class: "dialog-actions" }, back, ok));
  back.addEventListener("click", d.close);
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      try {
        await ctx.api("POST", "/approval-requests/" + encodeURIComponent(req.id) + "/cancel");
        d.close();
        ctx.announce("已撤回");
        reload();
      } catch (e) {
        err.textContent = conflictText(e);
        if (e.status === 409) reload();
      }
    }));
}

export async function render(root, ctx) {
  const body = page(root, "我的申请",
    "额度不够或需要新 Key 时在这里申请。审批按“团队负责人 → 部门负责人 → 企业管理层”逐级进行，金额越大需要的层级越多；最后一级通过后自动生效，临时提额到期自动恢复。");
  const status = h("select", null, h("option", { value: "" }, "全部"),
    ["pending", "approved", "rejected", "cancelled"].map((s) => h("option", { value: s }, label("approval", s))));
  const list = h("div");
  const load = () =>
    withStates(list, async () => {
      const q = status.value ? "&status=" + encodeURIComponent(status.value) : "";
      const data = await ctx.api("GET", "/approval-requests?view=mine" + q);
      if (!data.items.length) return empty(status.value ? "没有这个状态的申请。" : "还没有申请。");
      const rows = data.items.map((req) => [
        label("approvalKind", req.kind),
        h("span", null, requestSummary(req), h("br"), h("span", { class: "hint pre" }, "理由：" + req.reason)),
        steps(req, levelName),
        h("span", null, badge(label("approval", req.status), statusTone(req.status)), h("br"), h("span", { class: "hint" }, waitingText(req) || resultText(req))),
        datetime(req.created_at),
        req.can_cancel ? h("button", { type: "button", on: { click: () => cancelFlow(ctx, req, load) } }, "撤回") : "—",
      ]);
      return table("我的申请", ["类型", "内容", "审批进度", "状态", "提交时间" + tzNote(), "操作"], rows);
    });
  const quotaBtn = h("button", { type: "button", class: "primary", on: { click: () => quotaForm(ctx, load) } }, "申请临时提额");
  const keyBtn = h("button", { type: "button", on: { click: () => newKeyForm(ctx, load) } }, "申请新 Key");
  status.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, quotaBtn, keyBtn, field("状态", status)), list);
  const first = load();
  // 智能助手与“我的 AI”的链接用 ?new=… 直接打开对应的申请表单。
  if (ctx.params.new === "quota_increase") quotaForm(ctx, load);
  else if (ctx.params.new === "new_key") newKeyForm(ctx, load);
  await first;
}
