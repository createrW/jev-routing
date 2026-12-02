// “审批”：轮到我这一级的申请（通过或驳回）与我处理过的历史（计划 003 的 U11，R13、R14、R16）。
import { h } from "../dom.js";
import { datetime, label, ratio, tzNote, usdBrief } from "../format.js";
import { isEn, t } from "../i18n.js";
import { badge, conflictText, empty, kv, page, reasonDialog, steps, withStates } from "./common.js";
import { levelName, requestSummary, resultText, statusTone, waitingText } from "./my-requests.js";

// usageText 概括申请人今天与近 7 天的用量（已用 = 已结算 + 在途冻结）。
export function usageText(u) {
  if (!u) return "—";
  const used = (d) => (Number(d.settled_micros) || 0) + (Number(d.held_micros) || 0);
  const today = u.today || {};
  const week = (u.last_7_days || []).reduce((s, d) => s + used(d), 0);
  if (isEn()) {
    return "Today " + usdBrief(used(today)) + " / limit " + usdBrief(today.limit_micros) + " (" + ratio(used(today), today.limit_micros) + "%); trailing 7d total " + usdBrief(week);
  }
  return "今天已用 " + usdBrief(used(today)) + " / 上限 " + usdBrief(today.limit_micros) + "（" + ratio(used(today), today.limit_micros) + "%）；近 7 天合计 " + usdBrief(week);
}

// isFinalStep 报告当前步骤是否是最后一级（通过即生效）。current_step 从 0 开始。
export function isFinalStep(req) {
  return req.current_step === req.total_steps - 1;
}

// decideErrorText 把审批失败映射为提示文案。
export function decideErrorText(e) {
  if (e && e.code === "quota_extra_limit") return t("超过该员工每天临时提额的合计上限（期间可能有其他提额已生效），请驳回，或让申请人调整金额后重新提交。", "Exceeds the employee's daily combined temporary boost cap; reject or ask them to reduce the amount.");
  if (e && e.code === "requester_inactive") return t("申请人已不属于任何部门，请驳回这个申请。", "Requester no longer belongs to any department; reject this request.");
  if (e && e.code === "not_your_turn") return t("这个申请还在等前一级审批。", "Waiting on an earlier approval tier.");
  if (e && e.code === "self_decision") return t("不能审批自己的申请。", "You cannot approve your own request.");
  return conflictText(e);
}

export function decide(ctx, req, approve, reload) {
  const final = isFinalStep(req);
  const warning = approve
    ? final
      ? (req.kind === "new_key"
        ? t("这是最后一级，通过后立即生效并自动签发 Key。", "Final approval tier: takes effect immediately and auto-provisions the key.")
        : t("这是最后一级，通过后立即生效，到期自动恢复。", "Final approval tier: takes effect immediately and auto-reverts upon expiry."))
      : t("通过后转到下一级审批。", "Approving advances this request to the next tier.")
    : t("驳回后申请结束，申请人会看到原因。", "Rejecting closes the request and shows the reason to the requester.");
  return reasonDialog(approve ? t("通过申请", "Approve Request") : t("驳回申请", "Reject Request"), warning, approve ? t("确认通过", "Confirm Approval") : t("确认驳回", "Confirm Rejection"),
    async (value, dlg) => {
      const body = { step: req.current_step };
      if (approve) {
        if (value) body.comment = value;
      } else {
        body.reason = value;
      }
      try {
        await ctx.api("POST", "/approval-requests/" + encodeURIComponent(req.id) + (approve ? "/approve" : "/reject"), body);
      } catch (e) {
        // 状态已变化（别人处理了、申请人撤回了）：刷新列表，提示留在对话框里。
        if (e.status === 409 && e.code === "conflict") reload();
        throw e;
      }
      dlg.close();
      ctx.announce(approve ? (final ? t("已通过，申请已生效", "Approved and activated") : t("已通过，转到下一级", "Approved; forwarded to next tier")) : t("已驳回", "Rejected"));
      reload();
    },
    {
      required: !approve,
      tone: approve ? "primary" : "danger",
      label: approve ? t("审批意见（可选）", "Approval note (optional)") : t("驳回原因（必填）", "Rejection reason (required)"),
      emptyMessage: t("驳回时必须填写原因。", "Rejection reason is required."),
      errorText: decideErrorText,
      extra: [h("p", null, (req.requester_name || req.requester_id) + t("：", ": ") + requestSummary(req))],
    });
}

function card(req, ctx, reload) {
  const teamPart = req.team_name ? (isEn() ? " (" + req.team_name + ")" : "（" + req.team_name + "）") : "";
  return h("article", { class: "card approval" },
    h("h2", null, label("approvalKind", req.kind), " · ", req.requester_name || req.requester_id, teamPart),
    kv([
      [t("申请内容", "Request"), requestSummary(req)],
      [t("理由", "Reason"), h("span", { class: "pre" }, req.reason)],
      req.requester_usage ? [t("申请人用量", "Requester Usage"), usageText(req.requester_usage)] : null,
      [t("提交时间", "Submitted"), datetime(req.created_at) + tzNote()],
      [t("状态", "Status"), h("span", null, badge(label("approval", req.status), statusTone(req.status)), " ", waitingText(req) || resultText(req))],
    ]),
    steps(req, levelName),
    req.can_decide
      ? h("div", { class: "actions" },
        h("button", { type: "button", class: "primary", on: { click: () => decide(ctx, req, true, reload) } }, isFinalStep(req) ? t("通过并生效", "Approve & Activate") : t("通过", "Approve")),
        h("button", { type: "button", class: "danger", on: { click: () => decide(ctx, req, false, reload) } }, t("驳回", "Reject")))
      : null);
}

export async function render(root, ctx) {
  const body = page(root, t("审批", "Approvals"),
    t("这里只显示轮到你这一级的申请。最后一级通过后自动生效：提额立即可用、到期自动恢复；新 Key 自动签发。不能审批自己的申请，驳回必须填写原因。",
      "Shows requests awaiting your approval tier. Final approval activates quota boosts or provisions new keys in the same transaction. Self-approval is blocked."));
  let view = "pending";
  const pendingBtn = h("button", { type: "button", "aria-pressed": "true" }, t("待我审批", "Pending My Review"));
  const historyBtn = h("button", { type: "button", "aria-pressed": "false" }, t("我处理过的", "Decided History"));
  const list = h("div");
  const load = () =>
    withStates(list, async () => {
      const data = await ctx.api("GET", "/approval-requests?view=" + view);
      if (!data.items.length) return empty(view === "pending" ? t("没有待你审批的申请。", "No approvals waiting in your queue.") : t("你还没有处理过申请。", "No decided approvals yet."));
      return h("div", null, data.items.map((req) => card(req, ctx, load)));
    });
  const select = (v) => {
    view = v;
    pendingBtn.setAttribute("aria-pressed", String(v === "pending"));
    historyBtn.setAttribute("aria-pressed", String(v === "history"));
    load();
  };
  pendingBtn.addEventListener("click", () => select("pending"));
  historyBtn.addEventListener("click", () => select("history"));
  body.append(h("div", { class: "tabs", role: "group", "aria-label": t("审批视图", "Approvals view") }, pendingBtn, historyBtn,
    h("button", { type: "button", class: "link", on: { click: () => load() } }, t("刷新", "Refresh"))), list);
  await load();
}
