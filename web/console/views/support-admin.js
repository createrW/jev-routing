// “智能问答”（企业 AI 管理员）：问答量与识别情况、转人工队列（登记已转交外部系统）、最近的对话（计划 003 的 U11，R24）。
// 本版本不直接对接外部工单系统：管理员在系统外跟进后，在这里登记外部单号。
import { h } from "../dom.js";
import { datetime, label, percent, tzNote } from "../format.js";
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

export function intentLabel(intent) {
  return INTENT_LABELS[intent] || intent || "—";
}

function handoffFlow(ctx, esc, reload) {
  const ref = h("input", { type: "text", maxlength: "200", placeholder: "例如：外部工单号" });
  const note = h("textarea", { maxlength: "2000", rows: "3" });
  const err = inlineError();
  const ok = h("button", { type: "button", class: "primary" }, "确认已转交");
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog("登记已转交",
    h("p", null, "在外部系统（工单、IM 等）建好跟进记录后，在这里登记。登记后员工的对话保持“已转人工”。"),
    field("外部单号（可选）", ref), field("备注（可选）", note), err, h("div", { class: "dialog-actions" }, cancel, ok));
  cancel.addEventListener("click", d.close);
  ok.addEventListener("click", () =>
    submitGuard(ok, async () => {
      try {
        await ctx.api("POST", "/admin/support/escalations/" + encodeURIComponent(esc.id) + "/handoff", { external_ref: ref.value.trim(), note: note.value.trim() });
        d.close();
        ctx.announce("已登记转交");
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
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, String(data.questions || 0)), h("span", { class: "stat-label" }, "提问数")),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, answeredRate === null ? "—" : percent(answeredRate)), h("span", { class: "stat-label" }, "能直接回答")),
      h("li", { class: "stat" }, h("span", { class: "stat-value" }, String(data.pending_escalations || 0)), h("span", { class: "stat-label" }, "待转交"))),
    h("h3", null, "按意图"),
    Object.keys(data.by_intent || {}).length ? table("按意图统计", ["意图", "次数"], countRows(data.by_intent, intentLabel)) : empty("这段时间没有提问。"),
    h("h3", null, "转人工队列"),
    escalations.length
      ? table("转人工", ["员工", "时间" + tzNote(), "状态", "员工补充", "外部单号", "转交备注", "操作"], escalations.map((e) => [
        e.principal_id,
        datetime(e.created_at),
        badge(label("escalation", e.status), e.status === "pending" ? "warn" : "ok"),
        e.note ? h("span", { class: "pre" }, e.note) : "—",
        e.external_ref || "—",
        e.handoff_note ? h("span", { class: "pre" }, e.handoff_note) : e.handed_off_by ? "（" + e.handed_off_by + " 已登记）" : "—",
        e.status === "pending" ? h("button", { type: "button", class: "primary", on: { click: () => handoffFlow(ctx, e, reload) } }, "登记已转交") : datetime(e.handed_off_at),
      ]))
      : empty("没有转人工的对话。"),
    h("h3", null, "最近的对话"),
    threads.length
      ? table("最近的对话（问题已去敏）", ["员工", "更新时间" + tzNote(), "状态", "最近一个问题", "识别为"], threads.map((t) => {
        const lastQ = [...(t.messages || [])].reverse().find((m) => m.role === "user");
        const lastA = [...(t.messages || [])].reverse().find((m) => m.role === "bot");
        return [t.principal_id, datetime(t.updated_at), badge(t.status === "escalated" ? "已转人工" : "进行中", t.status === "escalated" ? "warn" : "info"),
          lastQ ? h("span", { class: "pre" }, lastQ.text) : "—", lastA ? intentLabel(lastA.intent) + (lastA.answered === false ? "（未能回答）" : "") : "—"];
      }))
      : empty("没有对话。"));
}

export async function render(root, ctx) {
  const body = page(root, "智能问答", "员工自助问答的使用情况与转人工队列。问题只保存去敏后的文字，并按保留期自动清理。");
  const days = h("select", null, [1, 7, 30].map((d) => h("option", { value: String(d), selected: d === 7 }, "最近 " + d + " 天")));
  const out = section("support-admin-h", "概览");
  const load = () => withStates(out.box, async () => node(await ctx.api("GET", "/admin/support?days=" + encodeURIComponent(days.value)), ctx, load));
  days.addEventListener("change", load);
  body.append(h("div", { class: "toolbar" }, field("时间范围", days), h("button", { type: "button", on: { click: () => load() } }, "刷新")), out.el);
  await load();
}
