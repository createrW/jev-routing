// “我的申请”：申请临时提额或新 Key，查看每一级的审批进度，撤回审批中的申请（计划 003 的 U11，R10–R15）。
import { submitIntent } from "../api.js";
import { h } from "../dom.js";
import { datetime, label, tzNote, usd, usdToMicros } from "../format.js";
import { isEn, joinList, t } from "../i18n.js";
import { badge, conflictText, dialog, empty, field, inlineError, page, steps, submitGuard, table, withStates } from "./common.js";

// positiveInt 解析正整数输入（天数），不合法时抛出带说明的错误。
function positiveInt(text, what) {
  const s = String(text ?? "").trim();
  if (!/^\d{1,4}$/.test(s) || Number(s) < 1) throw new Error(what + t("必须是正整数", " must be a positive integer"));
  return Number(s);
}

// quotaPayload 校验并生成提额申请的载荷（纯函数）。天数上限由服务端按企业配置校验。
export function quotaPayload(amountText, daysText) {
  const micros = usdToMicros(amountText);
  if (micros <= 0) throw new Error(t("每天增加的金额必须大于 0", "Daily increase must be greater than 0"));
  return { extra_micros_per_day: micros, days: positiveInt(daysText, t("持续天数", "Duration days")) };
}

// newKeyPayload 校验并生成新 Key 申请的载荷（纯函数）。
export function newKeyPayload(models, validityText, policy, purpose) {
  if (!models.length) throw new Error(t("请至少选择一个模型", "Select at least one model"));
  if (policy !== "downgrade" && policy !== "reject") throw new Error(t("请选择额度不足时的处理方式", "Select a budget fallback policy"));
  const p = String(purpose ?? "").trim();
  if (!p) throw new Error(t("请填写用途", "Purpose is required"));
  return { models: [...models], validity_days: positiveInt(validityText, t("有效期", "Validity days")), budget_policy: policy, purpose: p };
}

// requestSummary 返回申请内容的一句话说明（纯函数）。
export function requestSummary(req) {
  const p = req.payload || {};
  if (req.kind === "quota_increase") {
    return isEn()
      ? "+" + usd(p.extra_micros_per_day) + "/day for " + p.days + " days (" + usd(req.amount_micros) + " total)"
      : "每天增加 " + usd(p.extra_micros_per_day) + "，共 " + p.days + " 天（合计 " + usd(req.amount_micros) + "）";
  }
  if (req.kind === "new_key") {
    if (isEn()) {
      return "New key: " + joinList(p.models || []) + ", " + p.validity_days + " days validity, " +
        (p.budget_policy === "reject" ? "reject on tight quota" : "downgrade on tight quota") + (p.purpose ? "; purpose: " + p.purpose : "");
    }
    return "新 Key：" + (p.models || []).join("、") + "，有效期 " + p.validity_days + " 天，额度不足时" +
      (p.budget_policy === "reject" ? "直接拒绝" : "降到更便宜的模型") + (p.purpose ? "；用途：" + p.purpose : "");
  }
  return String(req.kind || "—");
}

// resultText 返回已通过申请的生效结果。
export function resultText(req) {
  if (req.status !== "approved") return "";
  const r = req.result || {};
  if (req.kind === "quota_increase") {
    return r.start_day
      ? t("已生效：" + r.start_day + " 至 " + r.end_day + "，到期自动恢复", "Active: " + r.start_day + " to " + r.end_day + ", auto-reverts")
      : t("已生效", "Active");
  }
  if (req.kind === "new_key") return t("Key 已签发，可在“我的 AI”中查看", "Key provisioned; view under My AI");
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
  if (!cur) return t("审批中", "Pending");
  return isEn()
    ? "Awaiting " + levelName(cur.level) + " (Step " + (req.current_step + 1) + " of " + req.total_steps + ")"
    : "等待" + levelName(cur.level) + "审批（第 " + (req.current_step + 1) + " / " + req.total_steps + " 级）";
}

// submitErrorText 把提交失败映射为提示文案。
export function submitErrorText(e) {
  if (!e) return "";
  switch (e.code) {
    case "quota_extra_limit":
      return t("超过每天临时提额的合计上限（已生效与审批中的提额都会计入）：", "Exceeds daily combined temporary boost cap (including active + pending): ") + e.message;
    case "no_approver":
      return t("目前没有可以审批这个申请的人，请联系企业 AI 管理员。", "No eligible approver found; contact an Enterprise AI Admin.");
    case "too_many_pending":
      return t("审批中的申请太多，请等已有申请处理完或先撤回一些。", "Too many pending requests; wait or withdraw an existing request first.");
    case "not_ai_user":
      return t("只有属于某个部门的员工才能提交申请。", "Only department members can submit approval requests.");
    case "invalid_request":
      return t("申请内容不符合要求：", "Invalid request payload: ") + e.message;
    default:
      return e.message || t("提交失败，请重试。", "Submit failed; retry.");
  }
}

function submittedText(res) {
  if (res && res.status === "approved") return t("申请已通过并生效", "Approved and active immediately");
  return t("已提交，", "Submitted, ") + (waitingText(res) || t("等待审批", "pending approval"));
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
  const amount = h("input", { type: "text", inputmode: "decimal", required: true, placeholder: t("例如 10", "e.g. 10") });
  const days = h("input", { type: "number", min: "1", step: "1", value: "7", required: true });
  const reason = h("textarea", { required: true, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, t("提交申请", "Submit"));
  const cancel = h("button", { type: "button" }, t("取消", "Cancel"));
  const d = dialog(t("申请临时提额", "Request Temporary Quota Boost"),
    h("p", null, t("全部审批通过后从当天起生效，到期自动恢复为基础额度。金额越大，需要的审批层级越多。", "Takes effect immediately once final approval passes and reverts automatically afterward. Larger totals require higher approval tiers.")),
    field(t("每天增加（美元）", "Extra per day (USD)"), amount), field(t("持续天数", "Duration (days)"), days, t("超过企业允许的最长天数时会提示", "Bounded by org max raise days")),
    field(t("理由（必填）", "Reason (required)"), reason, t("审批人会看到理由和你近 7 天的用量", "Approvers see your reason and trailing 7-day usage")), err, h("div", { class: "dialog-actions" }, cancel, ok));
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
        err.textContent = t("请填写理由。", "Reason is required.");
        reason.focus();
        return;
      }
      await submit(ctx, "quota_increase", payload, reason.value.trim(), d, err, reload, keyFor);
    }));
  amount.focus();
  return d;
}

export function newKeyForm(ctx, reload) {
  const models = h("fieldset", null, h("legend", null, t("模型范围", "Allowed Models")), h("p", { class: "hint" }, t("加载模型列表…", "Loading models…")));
  const validity = h("input", { type: "number", min: "1", step: "1", value: "30", required: true });
  const policy = h("select", null,
    h("option", { value: "downgrade" }, t("额度不足时降到更便宜的模型", "Downgrade to cheaper model when quota is tight")),
    h("option", { value: "reject" }, t("额度不足时直接拒绝", "Reject immediately when quota is tight")));
  const purpose = h("input", { type: "text", maxlength: "200", required: true, placeholder: t("例如：客服机器人项目", "e.g., Support bot service") });
  const reason = h("textarea", { required: true, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, t("提交申请", "Submit"));
  const cancel = h("button", { type: "button" }, t("取消", "Cancel"));
  const d = dialog(t("申请新 Key", "Request New Key"),
    h("p", null, t("新 Key 和默认 Key 共用你每天的额度；审批通过后自动签发，可在“我的 AI”中查看。", "Additional keys share your daily principal quota; provisioned automatically once approved.")),
    models, field(t("有效期（天）", "Validity (days)"), validity), field(t("额度不足时", "Quota Policy"), policy), field(t("用途（必填）", "Purpose (required)"), purpose), field(t("理由（必填）", "Reason (required)"), reason),
    err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  const boxes = [];
  const keyFor = submitIntent();
  ctx.api("GET", "/models").then((data) => {
    while (models.childNodes.length > 1) models.removeChild(models.childNodes[1]);
    for (const m of data.items || []) {
      const box = h("input", { type: "checkbox", value: m.id });
      boxes.push(box);
      models.appendChild(h("label", { class: "check" }, box, isEn() ? " " + m.id + " (" + label("tier", m.tier) + ")" : " " + m.id + "（" + label("tier", m.tier) + "）"));
    }
    if (!boxes.length) models.appendChild(h("p", { class: "hint" }, t("没有可用的模型。", "No active models available.")));
  }).catch((e) => {
    err.textContent = t("无法加载模型列表：", "Unable to load models: ") + e.message;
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
        err.textContent = t("请填写理由。", "Reason is required.");
        reason.focus();
        return;
      }
      await submit(ctx, "new_key", payload, reason.value.trim(), d, err, reload, keyFor);
    }));
  return d;
}

function cancelFlow(ctx, req, reload) {
  const err = inlineError();
  const ok = h("button", { type: "button", class: "danger" }, t("确认撤回", "Withdraw"));
  const back = h("button", { type: "button" }, t("取消", "Back"));
  const d = dialog(t("撤回申请", "Withdraw Request"), h("p", null, requestSummary(req)), h("p", null, t("撤回后申请结束；需要时可以重新提交。", "Withdrawing closes this application; you can submit a new one anytime.")), err,
    h("div", { class: "dialog-actions" }, back, ok));
  back.addEventListener("click", d.close);
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      try {
        await ctx.api("POST", "/approval-requests/" + encodeURIComponent(req.id) + "/cancel");
        d.close();
        ctx.announce(t("已撤回", "Withdrawn"));
        reload();
      } catch (e) {
        err.textContent = conflictText(e);
        if (e.status === 409) reload();
      }
    }));
}

export async function render(root, ctx) {
  const body = page(root, t("我的申请", "My Requests"),
    t("额度不够或需要新 Key 时在这里申请。审批按“团队负责人 → 部门负责人 → 企业管理层”逐级进行，金额越大需要的层级越多；最后一级通过后自动生效，临时提额到期自动恢复。",
      "Apply for temporary daily quota boosts or extra API keys. Requests route through Team Lead → Dept Head → Executive based on total size and take effect immediately on final approval."));
  const status = h("select", null, h("option", { value: "" }, t("全部", "All")),
    ["pending", "approved", "rejected", "cancelled"].map((s) => h("option", { value: s }, label("approval", s))));
  const list = h("div");
  const load = () =>
    withStates(list, async () => {
      const q = status.value ? "&status=" + encodeURIComponent(status.value) : "";
      const data = await ctx.api("GET", "/approval-requests?view=mine" + q);
      if (!data.items.length) return empty(status.value ? t("没有这个状态的申请。", "No requests match this status.") : t("还没有申请。", "No requests yet."));
      const rows = data.items.map((req) => [
        label("approvalKind", req.kind),
        h("span", null, requestSummary(req), h("br"), h("span", { class: "hint pre" }, t("理由：", "Reason: ") + req.reason)),
        steps(req, levelName),
        h("span", null, badge(label("approval", req.status), statusTone(req.status)), h("br"), h("span", { class: "hint" }, waitingText(req) || resultText(req))),
        datetime(req.created_at),
        req.can_cancel ? h("button", { type: "button", on: { click: () => cancelFlow(ctx, req, load) } }, t("撤回", "Withdraw")) : "—",
      ]);
      return table(t("我的申请", "My Requests"), [t("类型", "Kind"), t("内容", "Summary"), t("审批进度", "Approval Chain"), t("状态", "Status"), t("提交时间", "Submitted") + tzNote(), t("操作", "Actions")], rows);
    });
  const quotaBtn = h("button", { type: "button", class: "primary", on: { click: () => quotaForm(ctx, load) } }, t("申请临时提额", "Request Quota Boost"));
  const keyBtn = h("button", { type: "button", on: { click: () => newKeyForm(ctx, load) } }, t("申请新 Key", "Request New Key"));
  status.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, quotaBtn, keyBtn, field(t("状态", "Status"), status)), list);
  const first = load();
  // 智能助手与“我的 AI”的链接用 ?new=… 直接打开对应的申请表单。
  if (ctx.params.new === "quota_increase") quotaForm(ctx, load);
  else if (ctx.params.new === "new_key") newKeyForm(ctx, load);
  await first;
}
