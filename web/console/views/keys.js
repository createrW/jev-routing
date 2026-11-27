// “我的 Key”（工程师 / 经理）与“Key 管理”（运维 / 管理员）。
import { h, replace } from "../dom.js";
import { datetime, label, usd } from "../format.js";
import { badge, dialog, empty, field, inlineError, page, pager, submitGuard, table, withStates } from "./common.js";

const OPERATOR = new Set(["ops", "admin"]);

// keyViewModel 由 grant 状态决定界面文案与可用操作（纯函数）。
export function keyViewModel(grant, me) {
  const isOwner = grant.principal_id === me.id;
  const isOperator = OPERATOR.has(me.role);
  const vm = {
    id: grant.id,
    models: grant.models.join("、"),
    status: grant.effective_status,
    statusText: label("grant", grant.effective_status),
    tone: "muted",
    hint: "",
    actions: [],
    budget: {
      limit: usd(grant.budget.limit_micros),
      remaining: usd(grant.budget.remaining_micros),
      held: usd(grant.budget.held_micros),
      settled: usd(grant.budget.settled_micros),
    },
    expiresAt: datetime(grant.expires_at),
    keyPrefix: grant.key_prefix ? grant.key_prefix + "…" : "—",
  };
  switch (grant.effective_status) {
    case "issuing":
      vm.tone = "info";
      vm.hint = "机器人正在签发受限 Key，可稍后手动刷新。";
      vm.actions.push("refresh");
      break;
    case "active":
      vm.tone = "ok";
      if (grant.reveal_state === "unrevealed") {
        if (isOwner) vm.actions.push("reveal");
        vm.hint = isOwner ? "Key 只能领取一次，领取后请立即妥善保存。" : "等待申请人领取。";
      } else if (grant.reveal_state === "revealing") {
        vm.statusText = "领取处理中";
        vm.hint = "另一个领取请求正在进行，请稍后刷新。";
      } else {
        vm.hint = "已领取，如需重置请联系运维。";
        if (isOwner) vm.actions.push("reveal-disabled");
        if (isOperator) vm.actions.push("reset-reveal");
      }
      if (isOperator) vm.actions.push("revoke");
      break;
    case "revoked":
      vm.tone = "danger";
      vm.hint = grant.revoke_reason ? "撤销原因：" + grant.revoke_reason : "已撤销";
      break;
    case "expired":
      vm.hint = "已超过有效期，网关拒绝该 Key 的调用。";
      break;
  }
  return vm;
}

// revealErrorMessage 把领取失败映射为提示文案。
export function revealErrorMessage(err) {
  if (!err) return "";
  if (err.status === 410) return "该 Key 已经领取过。如果已丢失，请联系运维重置领取。";
  if (err.status === 409 && err.code === "reveal_in_progress") return "另一个领取请求正在进行，请稍后重试。";
  if (err.status === 409) return "该 Key 当前不可领取（不是有效状态）。";
  if (err.status === 502 || err.status === 0) return "暂时无法从网关读取 Key，请稍后重试。";
  if (err.status === 404) return "找不到该 Key，或你不是申请人。";
  return err.message || "领取失败，请重试。";
}

export async function render(root, ctx) {
  const operator = OPERATOR.has(ctx.me.role);
  const body = page(root, operator ? "Key 管理" : "我的 Key",
    "Key 是调用凭证；tokens 是用量；预算上限与费用以美元计。");
  const load = (cursor) =>
    withStates(body, async () => {
      const q = cursor ? "?cursor=" + encodeURIComponent(cursor) : "";
      const data = await ctx.api("GET", "/grants" + q);
      if (!data.items.length) return empty(operator ? "还没有任何 Key。" : "还没有 Key。先在“我的申请”中提交申请。");
      const rows = data.items.map((g) => {
        const vm = keyViewModel(g, ctx.me);
        return [
          h("span", { class: "mono" }, vm.keyPrefix),
          operator ? g.principal_id : vm.models,
          h("span", null, badge(vm.statusText, vm.tone), " ", label("reveal", g.reveal_state)),
          h("span", null, "剩余 ", vm.budget.remaining, " / 上限 ", vm.budget.limit, h("br"), "冻结 ", vm.budget.held, "，已结算 ", vm.budget.settled),
          vm.expiresAt,
          h("div", { class: "actions" }, h("p", { class: "hint" }, vm.hint), actionButtons(vm, g, ctx, () => load(cursor))),
        ];
      });
      return h("div", null,
        table(operator ? "全部 Key" : "我的 Key",
          ["Key 前缀", operator ? "申请人" : "模型范围", "状态", "预算（USD）", "有效期至", "操作"], rows),
        pager(data.next_cursor, load));
    });
  await load();
}

function actionButtons(vm, grant, ctx, reload) {
  return vm.actions.map((a) => {
    switch (a) {
      case "refresh":
        return h("button", { type: "button", on: { click: reload } }, "刷新");
      case "reveal":
        return h("button", { type: "button", class: "primary", on: { click: () => revealFlow(grant, ctx, reload) } }, "领取 Key");
      case "reveal-disabled":
        return h("button", { type: "button", disabled: true, title: "已领取，如需重置请联系运维" }, "已领取");
      case "reset-reveal":
        return h("button", { type: "button", on: { click: () => reasonFlow(ctx, "重置领取", "重置后申请人可以再领取一次同一个 Key。", "/grants/" + grant.id + "/reset-reveal", "已重置领取", reload) } }, "重置领取");
      case "revoke":
        return h("button", { type: "button", class: "danger", on: { click: () => reasonFlow(ctx, "撤销 Key", "撤销立即生效，该 Key 的后续调用都会被拒绝。", "/grants/" + grant.id + "/revoke", "已撤销该 Key", reload) } }, "撤销");
      default:
        return null;
    }
  });
}

export async function revealFlow(grant, ctx, reload) {
  const err = inlineError();
  const out = h("div", { class: "reveal-box" }, h("p", null, "正在领取…"));
  const closeBtn = h("button", { type: "button", disabled: true }, "关闭");
  const d = dialog("领取 Key", out, err, h("div", { class: "dialog-actions" }, closeBtn));
  // 请求在途或明文已展示时禁止 Esc 关闭：否则一次性明文会永久丢失；只能通过“关闭”按钮退出。
  let locked = true;
  d.el.addEventListener("cancel", (ev) => {
    if (locked) ev.preventDefault();
  });
  // 任何关闭路径（含错误后按 Esc）都刷新列表，避免仍显示“领取 Key”。
  d.el.addEventListener("close", () => reload());
  closeBtn.addEventListener("click", () => {
    locked = false;
    d.close();
  });
  try {
    // 领取请求不带 Idempotency-Key，明文只在此对话框中展示一次、不缓存。
    const res = await ctx.api("POST", "/grants/" + grant.id + "/reveal", undefined, { idempotent: false });
    const input = h("input", { type: "text", readOnly: true, value: res.key, class: "mono key-input", "aria-label": "Key 明文" });
    const copy = h("button", { type: "button", on: { click: async () => {
      try {
        await navigator.clipboard.writeText(input.value);
        ctx.announce("已复制到剪贴板");
      } catch {
        input.select();
        ctx.announce("无法自动复制，请手动复制选中的内容");
      }
    } } }, "复制");
    replace(out,
      h("p", { class: "warn-text" }, "这是唯一一次显示该 Key。关闭后不可再看，请立即保存到安全的位置。"),
      h("div", { class: "key-row" }, input, copy));
    closeBtn.disabled = false;
    input.focus();
  } catch (e) {
    replace(out);
    err.textContent = revealErrorMessage(e);
    locked = false;
    closeBtn.disabled = false;
  }
}

// reasonFlow 是需要填写原因并确认的操作（撤销、重置领取）。
function reasonFlow(ctx, title, warning, path, doneMessage, reload) {
  const reason = h("textarea", { required: true, maxlength: "2000", rows: "3" });
  const err = inlineError();
  const confirm = h("button", { type: "button", class: "danger" }, "确认" + title);
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog(title, h("p", null, warning), field("原因（必填）", reason), err, h("div", { class: "dialog-actions" }, cancel, confirm));
  cancel.addEventListener("click", d.close);
  confirm.addEventListener("click", () =>
    submitGuard(confirm, async () => {
      if (!reason.value.trim()) {
        err.textContent = "请填写原因。";
        reason.focus();
        return;
      }
      try {
        await ctx.api("POST", path, { reason: reason.value.trim() });
        d.close();
        ctx.announce(doneMessage);
        reload();
      } catch (e) {
        err.textContent = e.status === 403 ? "你的角色不能执行该操作。" : e.message;
      }
    }));
  reason.focus();
}
