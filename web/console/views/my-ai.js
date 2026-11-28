// “我的 AI”：今天的额度（企业时区 0 点刷新）、我的 Key（查看 / 复制）与近 14 天用量（计划 003 的 U11，R2、R5、R8）。
import { h, replace } from "../dom.js";
import { datetime, label, ratio, tzNote, usdBrief as usd } from "../format.js";
import { badge, dialog, empty, inlineError, kv, page, progress, section, table, toneFor, withStates } from "./common.js";

// quotaViewModel 由 /me/quota 的 quota 生成展示数据（纯函数）。已用 = 已结算 + 在途冻结。
export function quotaViewModel(q) {
  const settled = Number(q.settled_micros) || 0;
  const held = Number(q.held_micros) || 0;
  const remaining = Number(q.remaining_micros) || 0;
  const pct = ratio(settled + held, q.limit_micros);
  return {
    day: q.day || "—",
    pct,
    tone: remaining <= 0 ? "danger" : toneFor(pct),
    used: usd(settled + held),
    settled: usd(settled),
    held: usd(held),
    limit: usd(q.limit_micros),
    base: usd(q.base_micros),
    extra: Number(q.extra_micros) > 0 ? usd(q.extra_micros) : "",
    remaining: usd(Math.max(0, remaining)),
    exhausted: remaining <= 0,
    resetAt: datetime(q.reset_at),
    overrides: (q.overrides || []).map((o) => "临时提额 +" + usd(o.extra_micros_per_day) + "/天，" + o.start_day + " 至 " + o.end_day + "，到期自动恢复"),
  };
}

// keyViewModel 由 /me/keys 的一项生成展示数据与可用操作（纯函数）。
export function keyViewModel(k) {
  const reveals = k.reveals || {};
  const vm = {
    id: k.id,
    kind: label("grantKind", k.kind),
    prefix: k.key_prefix ? k.key_prefix + "…" : "—",
    models: (k.models || []).join("、") || "—",
    status: k.effective_status,
    statusText: label("grant", k.effective_status),
    tone: "muted",
    hint: "",
    canReveal: false,
    canRefresh: false,
    expiresAt: datetime(k.expires_at),
    lastRevealed: reveals.last_revealed_at ? datetime(reveals.last_revealed_at) : "从未查看",
    reveals7d: Number(reveals.count_7d) || 0,
  };
  switch (k.effective_status) {
    case "active":
      vm.tone = "ok";
      vm.canReveal = Boolean(k.key_prefix);
      vm.hint = "可以随时查看和复制，每次查看都记入审计。";
      break;
    case "issuing":
      vm.tone = "info";
      vm.canRefresh = true;
      vm.hint = "机器人正在签发，稍后刷新即可查看。";
      break;
    case "revoked":
      vm.tone = "danger";
      vm.hint = k.revoke_reason ? "撤销原因：" + k.revoke_reason : "已撤销";
      break;
    case "expired":
      vm.hint = "已过有效期，网关会拒绝这个 Key 的调用。";
      break;
  }
  return vm;
}

// revealErrorMessage 把查看失败映射为提示文案；429 带上需要等待的秒数（来自 Retry-After）。
export function revealErrorMessage(err) {
  if (!err) return "";
  if (err.status === 429) return "查看过于频繁，请" + (err.retryAfter > 0 ? " " + err.retryAfter + " 秒后" : "稍后") + "再试。";
  if (err.status === 409) return "这个 Key 当前不是有效状态，不能查看。";
  if (err.status === 502) return "暂时无法从网关读取 Key，请稍后重试。";
  if (err.status === 404) return "找不到这个 Key，或它不属于你。";
  return err.message || "查看失败，请重试。";
}

// revealFlow 打开“查看 Key”对话框。明文只放在对话框的输入框里：关闭时清空并移除对话框；
// 关闭之后才返回的响应直接丢弃（KTD6）。查看不带 Idempotency-Key，明文不进入任何缓存。
export async function revealFlow(key, ctx, reload) {
  const err = inlineError();
  const out = h("div", { class: "reveal-box" }, h("p", null, "正在读取…"));
  const closeBtn = h("button", { type: "button" }, "关闭");
  const d = dialog("查看 Key", out, err, h("div", { class: "dialog-actions" }, closeBtn));
  let closed = false;
  let input = null;
  const wipe = () => {
    if (closed) return;
    closed = true;
    if (input) input.value = "";
    replace(out);
  };
  // 关闭按钮与 Esc 立即标记关闭（浏览器的 close 事件是异步派发的），close 事件里刷新列表以显示新的查看记录。
  closeBtn.addEventListener("click", () => {
    wipe();
    d.close();
  });
  d.el.addEventListener("cancel", wipe);
  d.el.addEventListener("close", () => {
    wipe();
    reload();
  });
  try {
    const res = await ctx.api("POST", "/grants/" + encodeURIComponent(key.id) + "/reveal", undefined, { idempotent: false });
    if (closed) return;
    input = h("input", { type: "text", readOnly: true, value: res.key, class: "mono key-input", "aria-label": "Key 明文", autocomplete: "off", spellcheck: "false" });
    const copy = h("button", { type: "button" }, "复制");
    copy.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(input.value);
        ctx.announce("已复制到剪贴板");
      } catch {
        input.select();
        ctx.announce("无法自动复制，请手动复制选中的内容");
      }
    });
    replace(out,
      h("p", { class: "warn-text" }, "只在自己的程序或密钥管理工具里使用这个 Key，不要发给别人。每次查看都记入审计；怀疑泄露时请联系企业 AI 管理员撤销。"),
      h("div", { class: "key-row" }, input, copy));
    input.focus();
  } catch (e) {
    if (closed) return;
    replace(out);
    err.textContent = revealErrorMessage(e);
  }
}

// usageRows 由 /me/usage 的 items 生成每天的用量（纯函数）。
export function usageRows(items) {
  return (items || []).map((d) => {
    const used = (Number(d.settled_micros) || 0) + (Number(d.held_micros) || 0);
    return { day: d.day, used: usd(used), limit: usd(d.limit_micros), pct: ratio(used, d.limit_micros), held: usd(d.held_micros) };
  });
}

function quotaNode(data) {
  const q = quotaViewModel(data.quota || {});
  return h("div", { class: "card" },
    data.suspended ? h("p", { class: "warn-text", role: "alert" }, "你的 AI 使用已被企业 AI 管理员停用，Key 暂不可用。如有疑问请联系管理员。") : null,
    progress(q.pct, "今天已用 " + q.used + " / 上限 " + q.limit + "（" + q.pct + "%），剩余 " + q.remaining, q.tone),
    kv([
      ["日期", q.day + tzNote()],
      ["上限构成", "基础额度 " + q.base + (q.extra ? " + 临时提额 " + q.extra : "")],
      ["已结算", q.settled],
      ["在途冻结", h("span", null, q.held, " ", h("span", { class: "hint" }, "（进行中的请求按最坏情况先冻结，结束后多退少补）"))],
      ["刷新时间", q.resetAt + tzNote()],
    ]),
    q.overrides.length ? h("ul", { class: "notes" }, q.overrides.map((t) => h("li", null, t))) : null,
    h("p", { class: "actions" },
      q.exhausted ? h("strong", null, "今天的额度已用完。") : null,
      h("a", { href: "#/me/requests?new=quota_increase" }, "申请临时提额"),
      h("a", { href: "#/assistant" }, "问智能助手")));
}

function keysNode(data, ctx, reload) {
  if (!data.items.length) {
    return h("div", null, empty("还没有 Key。系统会自动为你开通默认 Key，请稍后刷新。"), h("button", { type: "button", on: { click: reload } }, "刷新"));
  }
  const rows = data.items.map((k) => {
    const vm = keyViewModel(k);
    return [
      h("span", { class: "mono nowrap" }, vm.prefix),
      h("span", { class: "nowrap" }, vm.kind),
      vm.models,
      badge(vm.statusText, vm.tone),
      vm.expiresAt,
      h("span", null, vm.lastRevealed, h("br"), h("span", { class: "hint nowrap" }, "近 7 天查看 " + vm.reveals7d + " 次")),
      h("div", { class: "actions" },
        vm.canReveal ? h("button", { type: "button", class: "primary", on: { click: () => revealFlow(k, ctx, reload) } }, "查看 Key") : null,
        vm.canRefresh ? h("button", { type: "button", on: { click: reload } }, "刷新") : null,
        h("p", { class: "hint" }, vm.hint)),
    ];
  });
  return h("div", null,
    data.suspended ? h("p", { class: "warn-text" }, "AI 使用已停用：网关拒绝你名下所有 Key 的调用。") : null,
    table("我的 Key", ["Key 前缀", "类型", "模型范围", "状态", "有效期至" + tzNote(), "最近查看", "操作"], rows),
    h("p", { class: "hint" }, "需要另一个 Key（例如给某个项目单独使用）？", h("a", { href: "#/me/requests?new=new_key" }, "提交新 Key 申请"), "，审批通过后自动签发。"));
}

// heightClass 把百分比换成 5% 一档的高度类（样式里的 h-0 … h-100）。
function heightClass(pct) {
  return "h-" + Math.round(Math.max(0, Math.min(100, Number(pct) || 0)) / 5) * 5;
}

function usageNode(data) {
  const rows = usageRows(data.items);
  if (!rows.length) return empty("还没有用量记录。");
  // 竖条图只作视觉提示（aria-hidden）：每根柱子是当天用掉的比例；同样的数据在下面的明细表里。
  return h("div", null,
    h("ol", { class: "vbars", "aria-hidden": "true" }, rows.map((r) =>
      h("li", { title: r.day + "：" + r.used + " / " + r.limit },
        h("span", { class: "vbar-value" }, r.pct ? r.pct + "%" : ""),
        h("span", { class: "vbar-track" }, h("span", { class: "vbar " + heightClass(r.pct) + " tone-" + toneFor(r.pct) })),
        h("span", { class: "vbar-day" }, String(r.day).slice(5))))),
    h("details", { class: "usage-details" }, h("summary", null, "每天的明细（" + data.from + " 至 " + data.to + tzNote() + "）"),
      table("每天的用量", ["日期", "已用", "上限", "使用率", "其中在途冻结"],
        rows.slice().reverse().map((r) => [r.day, r.used, r.limit, r.pct + "%", r.held]))));
}

export async function render(root, ctx) {
  const body = page(root, "我的 AI", "每天的 AI 额度按企业时区 0 点自动刷新；默认 Key 由系统自动开通，可以随时查看和复制。");
  const quota = section("quota-h", "今天的额度");
  const keys = section("keys-h", "我的 Key");
  const usage = section("usage-h", "近 14 天用量");
  body.append(quota.el, keys.el, usage.el);
  const loadKeys = () => withStates(keys.box, async () => keysNode(await ctx.api("GET", "/me/keys"), ctx, loadKeys));
  await Promise.all([
    withStates(quota.box, async () => quotaNode(await ctx.api("GET", "/me/quota"))),
    loadKeys(),
    withStates(usage.box, async () => usageNode(await ctx.api("GET", "/me/usage?days=14"))),
  ]);
}
