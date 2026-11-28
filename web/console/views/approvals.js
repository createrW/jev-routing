// “审批”：轮到我这一级的申请（通过或驳回）与我处理过的历史（计划 003 的 U11，R13、R14、R16）。
import { h } from "../dom.js";
import { datetime, label, ratio, tzNote, usdBrief } from "../format.js";
import { badge, conflictText, empty, kv, page, reasonDialog, steps, withStates } from "./common.js";
import { levelName, requestSummary, resultText, statusTone, waitingText } from "./my-requests.js";

// usageText 概括申请人今天与近 7 天的用量（已用 = 已结算 + 在途冻结）。
export function usageText(u) {
  if (!u) return "—";
  const used = (d) => (Number(d.settled_micros) || 0) + (Number(d.held_micros) || 0);
  const today = u.today || {};
  const week = (u.last_7_days || []).reduce((s, d) => s + used(d), 0);
  return "今天已用 " + usdBrief(used(today)) + " / 上限 " + usdBrief(today.limit_micros) + "（" + ratio(used(today), today.limit_micros) + "%）；近 7 天合计 " + usdBrief(week);
}

// isFinalStep 报告当前步骤是否是最后一级（通过即生效）。current_step 从 0 开始。
export function isFinalStep(req) {
  return req.current_step === req.total_steps - 1;
}

// decideErrorText 把审批失败映射为提示文案。
export function decideErrorText(e) {
  if (e && e.code === "quota_extra_limit") return "超过该员工每天临时提额的合计上限（期间可能有其他提额已生效），请驳回，或让申请人调整金额后重新提交。";
  if (e && e.code === "requester_inactive") return "申请人已不属于任何部门，请驳回这个申请。";
  if (e && e.code === "not_your_turn") return "这个申请还在等前一级审批。";
  if (e && e.code === "self_decision") return "不能审批自己的申请。";
  return conflictText(e);
}

export function decide(ctx, req, approve, reload) {
  const final = isFinalStep(req);
  const warning = approve
    ? final ? "这是最后一级，通过后立即生效" + (req.kind === "new_key" ? "并自动签发 Key。" : "，到期自动恢复。") : "通过后转到下一级审批。"
    : "驳回后申请结束，申请人会看到原因。";
  return reasonDialog(approve ? "通过申请" : "驳回申请", warning, approve ? "确认通过" : "确认驳回",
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
      ctx.announce(approve ? (final ? "已通过，申请已生效" : "已通过，转到下一级") : "已驳回");
      reload();
    },
    {
      required: !approve,
      tone: approve ? "primary" : "danger",
      label: approve ? "审批意见（可选）" : "驳回原因（必填）",
      emptyMessage: "驳回时必须填写原因。",
      errorText: decideErrorText,
      extra: [h("p", null, (req.requester_name || req.requester_id) + "：" + requestSummary(req))],
    });
}

function card(req, ctx, reload) {
  return h("article", { class: "card approval" },
    h("h2", null, label("approvalKind", req.kind), " · ", req.requester_name || req.requester_id, req.team_name ? "（" + req.team_name + "）" : ""),
    kv([
      ["申请内容", requestSummary(req)],
      ["理由", h("span", { class: "pre" }, req.reason)],
      req.requester_usage ? ["申请人用量", usageText(req.requester_usage)] : null,
      ["提交时间", datetime(req.created_at) + tzNote()],
      ["状态", h("span", null, badge(label("approval", req.status), statusTone(req.status)), " ", waitingText(req) || resultText(req))],
    ]),
    steps(req, levelName),
    req.can_decide
      ? h("div", { class: "actions" },
        h("button", { type: "button", class: "primary", on: { click: () => decide(ctx, req, true, reload) } }, isFinalStep(req) ? "通过并生效" : "通过"),
        h("button", { type: "button", class: "danger", on: { click: () => decide(ctx, req, false, reload) } }, "驳回"))
      : null);
}

export async function render(root, ctx) {
  const body = page(root, "审批",
    "这里只显示轮到你这一级的申请。最后一级通过后自动生效：提额立即可用、到期自动恢复；新 Key 自动签发。不能审批自己的申请，驳回必须填写原因。");
  let view = "pending";
  const pendingBtn = h("button", { type: "button", "aria-pressed": "true" }, "待我审批");
  const historyBtn = h("button", { type: "button", "aria-pressed": "false" }, "我处理过的");
  const list = h("div");
  const load = () =>
    withStates(list, async () => {
      const data = await ctx.api("GET", "/approval-requests?view=" + view);
      if (!data.items.length) return empty(view === "pending" ? "没有待你审批的申请。" : "你还没有处理过申请。");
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
  body.append(h("div", { class: "tabs", role: "group", "aria-label": "审批视图" }, pendingBtn, historyBtn,
    h("button", { type: "button", class: "link", on: { click: () => load() } }, "刷新")), list);
  await load();
}
