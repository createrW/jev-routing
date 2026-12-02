// 对账（运维 / 管理员）：未知 usage、费用不一致与证据不匹配；接受或调整（USD 输入，原因必填，提交前确认差额）。
import { h, replace } from "../dom.js";
import { label, settlement, usd, usdToMicros } from "../format.js";
import { isEn, t } from "../i18n.js";
import { badge, dialog, empty, field, inlineError, page, pager, submitGuard, table, withStates } from "./common.js";

// reconViewModel 生成对账项的展示数据（纯函数）。
export function reconViewModel(item) {
  const details = item.details && typeof item.details === "object" ? item.details : {};
  const provisional = details.provisional_micros;
  const s = settlement(item.reservation_state);
  return {
    id: item.id,
    kind: label("reconKind", item.kind),
    reason: label("reconReason", item.reason),
    requestId: item.reservation_id || "—",
    attempt: item.attempt_no === null || item.attempt_no === undefined ? "—" : "#" + item.attempt_no,
    state: item.reservation_state ? s.text : "—",
    estimated: s.estimated,
    charged: usd(item.settled_micros),
    provisional: provisional === undefined ? "—" : usd(provisional),
    reserve: usd(item.reserve_micros),
    open: item.status === "open",
    canAdjust: item.status === "open" && (item.reservation_state === "provisional" || item.reservation_state === "reconciled"),
    status: item.status === "open"
      ? t("待处理", "Open")
      : (isEn() ? "Resolved (" + (item.resolution || "—") + ", " + (item.resolved_by || "—") + ")" : "已解决（" + (item.resolution || "—") + "，" + (item.resolved_by || "—") + "）"),
    mismatch: item.kind === "evidence_mismatch" ? (details.field ? t("不匹配字段：", "Mismatched field: ") + details.field : "") : "",
  };
}

// adjustmentPreview 把 USD 输入换算为 micro-USD，并计算调整后的金额与差额。
export function adjustmentPreview(currentMicros, input) {
  const delta = usdToMicros(input);
  if (delta === 0) throw new Error(t("调整金额不能为 0", "Adjustment cannot be $0"));
  const after = currentMicros + delta;
  if (after < 0) throw new Error(t("调整后的金额不能为负数", "Adjusted balance cannot be negative"));
  return { delta, after, text: t("调整 ", "Adjust ") + usd(delta) + (isEn() ? ": " : "：") + usd(currentMicros) + " → " + usd(after) };
}

// itemErrorMessage 把接受 / 调整失败映射为行内提示。
export function itemErrorMessage(err) {
  if (!err) return "";
  if (err.status === 400) return t("请填写原因（必填），并输入非零的调整金额。", "Provide a reason and a non-zero adjustment amount.");
  if (err.status === 403) return t("该 grant 的申请人不能调整自己的费用；请由其他运维处理。", "Grant requester cannot self-adjust; assign another AI Admin.");
  if (err.status === 409) return t("该对账项已处理或当前状态不允许调整：", "Item already resolved or state forbids adjustment: ") + err.message;
  return err.message || t("操作失败", "Action failed");
}

export async function render(root, ctx) {
  const body = page(root, t("对账", "Reconciliation"), t("宽限期后仍无法确认 usage 的请求按“已交付估算 + 尾部余量”临时结算；迟到的 usage 会自动更正。费用不一致只提示，不自动调整。", "Requests missing usage after the grace period settle provisionally (delivered estimate + tail allowance); late usage auto-reconciles. Cost mismatches require explicit review."));
  const status = h("select", null, h("option", { value: "open" }, t("待处理", "Open")), h("option", { value: "" }, t("全部", "All")));
  const result = h("p", { class: "hint", role: "status" });
  const runBtn = h("button", { type: "button" }, t("立即对账", "Run Reconcile Sweep"));
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (status.value) q.set("status", status.value);
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/reconciliation?" + q.toString());
      if (!data.items.length) return empty(t("没有对账项。", "No reconciliation items."));
      const rows = data.items.map((it) => {
        const vm = reconViewModel(it);
        return [vm.kind, h("span", null, vm.reason, vm.mismatch ? h("br") : null, vm.mismatch),
          vm.requestId === "—" ? "—" : h("a", { href: "#/requests/" + encodeURIComponent(vm.requestId), class: "mono" }, vm.requestId),
          h("span", null, vm.state, vm.estimated ? badge(t("估算", "Est."), "warn") : null),
          isEn() ? vm.charged + " (prov. " + vm.provisional + ", held " + vm.reserve + ")" : vm.charged + "（临时 " + vm.provisional + "，冻结 " + vm.reserve + "）",
          vm.status,
          vm.open ? h("div", { class: "actions" },
            h("button", { type: "button", on: { click: () => act(ctx, it, vm, false, () => load()) } }, t("接受", "Accept")),
            vm.canAdjust ? h("button", { type: "button", on: { click: () => act(ctx, it, vm, true, () => load()) } }, t("调整", "Adjust")) : null) : "—"];
      });
      return h("div", null, table(t("对账项", "Reconciliation Queue"), [t("类型", "Kind"), t("原因", "Reason"), t("请求", "Request"), t("结算状态", "Settlement"), t("金额", "Amounts"), t("状态", "Status"), t("操作", "Actions")], rows), pager(data.next_cursor, load));
    });
  runBtn.addEventListener("click", () =>
    submitGuard(runBtn, async () => {
      try {
        const res = await ctx.api("POST", "/reconciliation/run");
        const r = res.report;
        result.textContent = isEn()
          ? `Sweep: released=${r.swept_released}, usage_unknown=${r.swept_usage_unknown}, resolved=${r.resolved_with_usage}, provisional=${r.provisional}, mismatches=${r.cost_mismatches}`
          : `本轮：清扫释放 ${r.swept_released}，转为未知 ${r.swept_usage_unknown}，按实际结算 ${r.resolved_with_usage}，临时结算 ${r.provisional}，费用不一致 ${r.cost_mismatches}`;
        load();
      } catch (e) {
        result.textContent = t("对账失败：", "Reconcile failed: ") + e.message;
      }
    }));
  status.addEventListener("change", () => load());
  body.append(h("div", { class: "toolbar" }, field(t("状态", "Status"), status), runBtn), result, list);
  await load();
}

function act(ctx, item, vm, adjust, reload) {
  const reason = h("textarea", { maxlength: "2000", rows: "3", required: true });
  const amount = h("input", { type: "text", inputmode: "decimal", placeholder: t("例如 -0.0125", "e.g. -0.0125") });
  const preview = h("p", { class: "preview", "aria-live": "polite" });
  const err = inlineError();
  const confirm = h("button", { type: "button", class: "primary" }, adjust ? t("下一步：确认差额", "Next: Preview Delta") : t("确认接受", "Confirm Accept"));
  const cancel = h("button", { type: "button" }, t("取消", "Cancel"));
  const d = dialog(adjust ? t("调整对账项", "Adjust Ledger Item") : t("接受对账项", "Accept Ledger Item"),
    h("p", null, vm.kind + " · " + vm.reason + t(" · 当前金额 ", " · Current ") + vm.charged),
    adjust ? field(t("调整金额（USD，带符号）", "Adjustment Delta (signed USD)"), amount, t("负数表示减少费用", "Negative reduces billed amount")) : null,
    field(t("原因（必填）", "Reason (required)"), reason), preview, err, h("div", { class: "dialog-actions" }, cancel, confirm));
  cancel.addEventListener("click", d.close);
  let confirmed = !adjust;
  let delta = 0;
  confirm.addEventListener("click", () =>
    submitGuard(confirm, async () => {
      err.textContent = "";
      if (!reason.value.trim()) {
        err.textContent = itemErrorMessage({ status: 400 });
        reason.focus();
        return;
      }
      if (adjust && !confirmed) {
        try {
          const p = adjustmentPreview(item.settled_micros || 0, amount.value);
          delta = p.delta;
          replace(preview, p.text);
          confirm.textContent = t("确认调整", "Confirm Adjustment");
          confirmed = true;
        } catch (e) {
          err.textContent = e.message;
        }
        return;
      }
      try {
        const body = adjust ? { reason: reason.value.trim(), amount_micros: delta } : { reason: reason.value.trim() };
        await ctx.api("POST", "/reconciliation/" + item.id + (adjust ? "/adjust" : "/accept"), body);
        d.close();
        ctx.announce(adjust ? t("已调整", "Adjusted") : t("已接受", "Accepted"));
        reload();
      } catch (e) {
        err.textContent = itemErrorMessage(e);
      }
    }));
  amount.addEventListener("input", () => {
    confirmed = false;
    confirm.textContent = t("下一步：确认差额", "Next: Preview Delta");
    replace(preview);
  });
  (adjust ? amount : reason).focus();
}
