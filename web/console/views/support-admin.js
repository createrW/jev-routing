// “智能问答”（企业 AI 管理员）：问答量与识别情况、转人工队列（登记已转交外部系统）、最近的对话（计划 003 的 U11，R24）。
// 本版本不直接对接外部工单系统：管理员在系统外跟进后，在这里登记外部单号。
import { h } from "../dom.js";
import { datetime, label, percent, tzNote } from "../format.js";
import { isEn, t } from "../i18n.js";
import { badge, conflictText, countRows, dialog, empty, field, inlineError, page, section, submitGuard, table, withStates } from "./common.js";

export const INTENT_LABELS = {
  greeting: "打招呼",
  quota_today: "今天的额度",
  why_rejected: "被拒原因",
  how_raise: "怎么提额",
  request_status: "申请进度",
  view_key: "查看 Key",
  new_key: "新 Key",
  models: "可用模型",
  usage: "用量",
  handoff: "要求转人工",
  unknown: "未识别",
};

const INTENT_LABELS_EN = {
  greeting: "Greeting",
  quota_today: "Quota Today",
  why_rejected: "Why Rejected",
  how_raise: "How to Boost Quota",
  request_status: "Request Status",
  view_key: "Reveal Key",
  new_key: "New Key",
  models: "Models & Pricing",
  usage: "Usage History",
  handoff: "Human Escalation",
  unknown: "Unrecognized",
};

export function intentLabel(intent) {
  const dict = isEn() ? INTENT_LABELS_EN : INTENT_LABELS;
  return dict[intent] || intent || "—";
}

function handoffFlow(ctx, esc, reload) {
  const ref = h("input", { type: "text", maxlength: "200", placeholder: t("例如：外部工单号", "e.g., JIRA-AI-402") });
  const note = h("textarea", { maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, t("确认已转交", "Confirm Handoff"));
  const cancel = h("button", { type: "button" }, t("取消", "Cancel"));
  const d = dialog(t("登记已转交", "Record Ticket Handoff"),
    h("p", null, t("在外部系统（工单、IM 等）建好跟进记录后，在这里登记。登记后员工的对话保持“已转人工”。", "Log the external ticket or IM thread reference after triaging outside the gateway.")),
    field(t("外部单号（可选）", "External Ticket Ref (optional)"), ref), field(t("备注（可选）", "Handoff Note (optional)"), note), err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      try {
        await ctx.api("POST", "/admin/support/escalations/" + encodeURIComponent(esc.id) + "/handoff", { external_ref: ref.value.trim(), note: note.value.trim() });
        d.close();
        ctx.announce(t("已登记转交", "Handoff recorded"));
        reload();
      } catch (e) {
        err.textContent = conflictText(e);
        if (e.status === 409) reload();
      }
    }));
  ref.focus();
}

function node(data, ctx, reload) {
  const answeredRate = data.questions ? data.answered / data.questions : null;
  const escalations = data.escalations || [];
  const threads = data.recent_threads || [];
  return h("div", null,
    h("ul", { class: "stats" },
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, String(data.questions || 0)), h("span", { class: "stat-label" }, t("提问数", "Questions"))),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, answeredRate === null ? "—" : percent(answeredRate)), h("span", { class: "stat-label" }, t("能直接回答", "Auto-Answered"))),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, String(data.pending_escalations || 0)), h("span", { class: "stat-label" }, t("待转交", "Pending Escalations")))),
    h("h3", null, t("按意图", "By Intent")),
    Object.keys(data.by_intent || {}).length ? table(t("按意图统计", "Questions by Intent"), [t("意图", "Intent"), t("次数", "Count")], countRows(data.by_intent, intentLabel)) : empty(t("这段时间没有提问。", "No questions in this window.")),
    h("h3", null, t("转人工队列", "Escalation Queue")),
    escalations.length
      ? table(t("转人工", "Escalations"), [t("员工", "Principal"), t("时间", "Time") + tzNote(), t("状态", "Status"), t("员工补充", "User Note"), t("外部单号", "External Ref"), t("转交备注", "Handoff Note"), t("操作", "Action")], escalations.map((e) => [
        e.principal_id,
        datetime(e.created_at),
        badge(label("escalation", e.status), e.status === "pending" ? "warn" : "ok"),
        e.note ? h("span", { class: "pre" }, e.note) : "—",
        e.external_ref || "—",
        e.handoff_note ? h("span", { class: "pre" }, e.handoff_note) : e.handed_off_by ? (isEn() ? "(" + e.handed_off_by + " recorded)" : "（" + e.handed_off_by + " 已登记）") : "—",
        e.status === "pending" ? h("button", { type: "button", class: "primary", on: { click: () => handoffFlow(ctx, e, reload) } }, t("登记已转交", "Record Handoff")) : datetime(e.handed_off_at),
      ]))
      : empty(t("没有转人工的对话。", "No escalations yet.")),
    h("h3", null, t("最近的对话", "Recent Threads")),
    threads.length
      ? table(t("最近的对话（问题已去敏）", "Recent Threads (Scrubbed)"), [t("员工", "Principal"), t("更新时间", "Updated") + tzNote(), t("状态", "Status"), t("最近一个问题", "Latest Question"), t("识别为", "Classified Intent")], threads.map((th) => {
        const lastQ = [...(th.messages || [])].reverse().find((m) => m.role === "user");
        const lastA = [...(th.messages || [])].reverse().find((m) => m.role === "bot");
        return [th.principal_id, datetime(th.updated_at), badge(th.status === "escalated" ? t("已转人工", "Escalated") : t("进行中", "Open"), th.status === "escalated" ? "warn" : "info"),
          lastQ ? h("span", { class: "pre" }, lastQ.text) : "—", lastA ? intentLabel(lastA.intent) + (lastA.answered === false ? t("（未能回答）", " (unanswered)") : "") : "—"];
      }))
      : empty(t("没有对话。", "No conversation threads.")));
}

export async function render(root, ctx) {
  const body = page(root, t("智能问答", "Support Ops"), t("员工自助问答的使用情况与转人工队列。问题只保存去敏后的文字，并按保留期自动清理。", "Self-service assistant metrics and human-escalation queue. Only scrubbed question text is retained until retention purge."));
  const days = h("select", null, [1, 7, 30].map((d) => h("option", { value: String(d), selected: d === 7 }, isEn() ? "Last " + d + " days" : "最近 " + d + " 天")));
  const out = section("support-admin-h", t("概览", "Overview"));
  const load = () => withStates(out.box, async () => node(await ctx.api("GET", "/admin/support?days=" + encodeURIComponent(days.value)), ctx, load));
  days.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, field(t("时间范围", "Window"), days), h("button", { type: "button", on: { click: () => load() } }, t("刷新", "Refresh"))), out.el);
  await load();
}
