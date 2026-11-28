// “智能助手”：员工自助问答（额度、被拒原因、怎么提额或申请新 Key 等），答不了时可以转人工（计划 003 的 U11，R20–R23）。
// 回答只作为纯文本插入；动作链接只接受控制台内部路由（#/…）。
import { h, replace } from "../dom.js";
import { datetime } from "../format.js";
import { field, inlineError, page, submitGuard, withStates } from "./common.js";

export const MAX_QUESTION_CHARS = 500;

// safeActions 只保留指向控制台内部路由的动作链接。
export function safeActions(actions) {
  return (actions || []).filter((a) => a && typeof a.href === "string" && /^#\/[^/\\]/.test(a.href) && typeof a.label === "string");
}

// askErrorText 把提问失败映射为提示文案。
export function askErrorText(e) {
  if (!e) return "";
  if (e.status === 429) return "提问太频繁，请" + (e.retryAfter > 0 ? " " + e.retryAfter + " 秒后" : "稍后") + "再试。";
  if (e.status === 503) return "智能助手暂时不可用，请稍后再试，或直接联系企业 AI 管理员。";
  if (e.status === 400) return "问题不符合要求：" + e.message;
  return e.message || "提问失败，请重试。";
}

function messageNode(m) {
  const mine = m.role === "user";
  return h("div", { class: "msg " + (mine ? "msg-user" : "msg-bot") },
    h("p", { class: "msg-who" }, mine ? "你" : "智能助手", m.created_at ? h("span", { class: "hint" }, " " + datetime(m.created_at)) : null),
    h("p", { class: "pre" }, m.text));
}

export async function render(root, ctx) {
  const body = page(root, "智能助手",
    "可以问：今天还剩多少额度、某个请求为什么被拒绝、怎么申请提额或新 Key、怎么查看 Key 等。答不了的问题可以转人工。请不要在问题里粘贴 Key、密码等敏感内容（疑似密钥会被自动去掉）。");
  const log = h("div", { class: "chat", role: "log", "aria-label": "对话记录" });
  const input = h("textarea", { rows: "3", maxlength: String(MAX_QUESTION_CHARS), required: true, placeholder: "例如：我今天还剩多少额度？" });
  const err = inlineError();
  const send = h("button", { type: "submit", class: "primary" }, "提问");
  const handoffBox = h("div");
  const form = h("form", { class: "ask card" }, field("你的问题", input, "最多 " + MAX_QUESTION_CHARS + " 字"), err, h("div", { class: "actions" }, send), handoffBox);
  let threadId = "";
  let escalated = false;
  // 历史对话加载期间不能提问：否则加载结果会整体替换掉刚问的问答，并把对话 id 改回旧值（评审 #15）。
  // 用标志而不只靠按钮禁用：提问结束时 submitGuard 会重新启用按钮，而错误页上的“重试”可能正在重新加载历史。
  let historyLoading = false;

  const showHandoff = () => {
    if (!threadId || escalated) return;
    const note = h("input", { type: "text", maxlength: "500", placeholder: "补充说明（可选）" });
    const btn = h("button", { type: "button" }, "转人工");
    const hint = h("p", { class: "hint", role: "status" });
    btn.addEventListener("click", () =>
      submitGuard(btn, async () => {
        try {
          await ctx.api("POST", "/support/threads/" + encodeURIComponent(threadId) + "/escalate", { note: note.value.trim() });
          escalated = true;
          replace(handoffBox, h("p", { class: "warn-text", role: "status" }, "已转人工：企业 AI 管理员会在系统外跟进并联系你。之后的提问会开始新的对话。"));
          threadId = "";
          ctx.announce("已转人工");
        } catch (e) {
          hint.textContent = e.status === 409 ? "这个对话已经转过人工。" : e.message;
        }
      }));
    replace(handoffBox, h("div", { class: "handoff" }, h("p", null, "需要人工帮助？"), field("补充说明", note), btn, hint));
  };

  form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    if (historyLoading) {
      err.textContent = "正在加载历史对话，请稍候再问。";
      return;
    }
    submitGuard(send, async () => {
      const question = input.value.trim();
      if (!question) {
        err.textContent = "请输入问题。";
        input.focus();
        return;
      }
      err.textContent = "";
      try {
        const res = await ctx.api("POST", "/support/ask", threadId ? { thread_id: threadId, question } : { question });
        if (log.querySelector && log.querySelector(".state")) replace(log);
        threadId = res.thread_id || threadId;
        escalated = false;
        input.value = "";
        const now = new Date().toISOString();
        log.appendChild(messageNode({ role: "user", text: res.question || question, created_at: now }));
        const actions = safeActions(res.actions);
        log.appendChild(h("div", { class: "msg msg-bot" },
          h("p", { class: "msg-who" }, "智能助手", h("span", { class: "hint" }, " " + datetime(now))),
          h("p", { class: "pre" }, res.text),
          actions.length ? h("p", { class: "actions" }, actions.map((a) => h("a", { href: a.href }, a.label))) : null));
        ctx.announce(res.text);
        if (res.offer_handoff || res.answered === false) showHandoff();
        else replace(handoffBox);
        input.focus();
      } catch (e) {
        err.textContent = askErrorText(e);
      }
    });
  });

  body.append(log, form);
  // 错误页的“重试”会再次调用同一个 producer，因此标志与按钮状态放在 producer 里维护。
  await withStates(log, async () => {
    historyLoading = true;
    send.disabled = true;
    try {
      const data = await ctx.api("GET", "/support/threads");
      const latest = (data.items || [])[0];
      if (!latest || !latest.messages || !latest.messages.length) {
        return h("p", { class: "hint state" }, "还没有对话。试试问：“我今天还剩多少额度？”");
      }
      // 只延续未转人工的最近一个对话；转过人工的对话只显示记录。
      threadId = latest.status === "open" ? latest.id : "";
      return h("div", { class: "chat-thread" },
        latest.status === "escalated" ? h("p", { class: "hint" }, "上一个对话已转人工，下面是记录；新的提问会开始新对话。") : null,
        latest.messages.map(messageNode));
    } finally {
      historyLoading = false;
      send.disabled = false;
    }
  });
}
