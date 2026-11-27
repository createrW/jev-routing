// 对账（运维 / 管理员）：未知 usage、费用不一致与证据不匹配；接受或调整（USD 输入，原因必填，提交前确认差额）。
import { h, replace } from "../dom.js";
import { label, settlement, usd, usdToMicros } from "../format.js";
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
    status: item.status === "open" ? "待处理" : "已解决（" + (item.resolution || "—") + "，" + (item.resolved_by || "—") + "）",
    mismatch: item.kind === "evidence_mismatch" ? (details.field ? "不匹配字段：" + details.field : "") : "",
  };
}

// adjustmentPreview 把 USD 输入换算为 micro-USD，并计算调整后的金额与差额。
export function adjustmentPreview(currentMicros, input) {
  const delta = usdToMicros(input);
  if (delta === 0) throw new Error("调整金额不能为 0");
  const after = currentMicros + delta;
  if (after < 0) throw new Error("调整后的金额不能为负数");
  return { delta, after, text: "调整 " + usd(delta) + "：" + usd(currentMicros) + " → " + usd(after) };
}

// itemErrorMessage 把接受 / 调整失败映射为行内提示。
export function itemErrorMessage(err) {
  if (!err) return "";
  if (err.status === 400) return "请填写原因（必填），并输入非零的调整金额。";
  if (err.status === 403) return "该 grant 的申请人不能调整自己的费用；请由其他运维处理。";
  if (err.status === 409) return "该对账项已处理或当前状态不允许调整：" + err.message;
  return err.message || "操作失败";
}

export async function render(root, ctx) {
  const body = page(root, "对账", "宽限期后仍无法确认 usage 的请求按“已交付估算 + 尾部余量”临时结算；迟到的 usage 会自动更正。费用不一致只提示，不自动调整。");
  const status = h("select", null, h("option", { value: "open" }, "待处理"), h("option", { value: "" }, "全部"));
  const result = h("p", { class: "hint", role: "status" });
  const runBtn = h("button", { type: "button" }, "立即对账");
  const list = h("div");
  const load = (cursor) =>
    withStates(list, async () => {
      const q = new URLSearchParams();
      if (status.value) q.set("status", status.value);
      if (cursor) q.set("cursor", cursor);
      const data = await ctx.api("GET", "/reconciliation?" + q.toString());
      if (!data.items.length) return empty("没有对账项。");
      const rows = data.items.map((it) => {
        const vm = reconViewModel(it);
        return [vm.kind, h("span", null, vm.reason, vm.mismatch ? h("br") : null, vm.mismatch),
          vm.requestId === "—" ? "—" : h("a", { href: "#/requests/" + encodeURIComponent(vm.requestId), class: "mono" }, vm.requestId),
          h("span", null, vm.state, vm.estimated ? badge("估算", "warn") : null),
          vm.charged + "（临时 " + vm.provisional + "，冻结 " + vm.reserve + "）", vm.status,
          vm.open ? h("div", { class: "actions" },
            h("button", { type: "button", on: { click: () => act(ctx, it, vm, false, () => load()) } }, "接受"),
            vm.canAdjust ? h("button", { type: "button", on: { click: () => act(ctx, it, vm, true, () => load()) } }, "调整") : null) : "—"];
      });
      return h("div", null, table("对账项", ["类型", "原因", "请求", "结算状态", "金额", "状态", "操作"], rows), pager(data.next_cursor, load));
    });
  runBtn.addEventListener("click", () =>
    submitGuard(runBtn, async () => {
      try {
        const res = await ctx.api("POST", "/reconciliation/run");
        const r = res.report;
        result.textContent = `本轮：清扫释放 ${r.swept_released}，转为未知 ${r.swept_usage_unknown}，按实际结算 ${r.resolved_with_usage}，临时结算 ${r.provisional}，费用不一致 ${r.cost_mismatches}`;
        load();
      } catch (e) {
        result.textContent = "对账失败：" + e.message;
      }
    }));
  status.addEventListener("change", () => load());
  body.append(h("div", { class: "toolbar" }, field("状态", status), runBtn), result, list);
  await load();
}

function act(ctx, item, vm, adjust, reload) {
  const reason = h("textarea", { maxlength: "2000", rows: "3", required: true });
  const amount = h("input", { type: "text", inputmode: "decimal", placeholder: "例如 -0.0125" });
  const preview = h("p", { class: "preview", "aria-live": "polite" });
  const err = inlineError();
  const confirm = h("button", { type: "button", class: "primary" }, adjust ? "下一步：确认差额" : "确认接受");
  const cancel = h("button", { type: "button" }, "取消");
  const d = dialog(adjust ? "调整对账项" : "接受对账项",
    h("p", null, vm.kind + " · " + vm.reason + " · 当前金额 " + vm.charged),
    adjust ? field("调整金额（USD，带符号）", amount, "负数表示减少费用") : null,
    field("原因（必填）", reason), preview, err, h("div", { class: "dialog-actions" }, cancel, confirm));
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
          confirm.textContent = "确认调整";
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
        ctx.announce(adjust ? "已调整" : "已接受");
        reload();
      } catch (e) {
        err.textContent = itemErrorMessage(e);
      }
    }));
  amount.addEventListener("input", () => {
    confirmed = false;
    confirm.textContent = "下一步：确认差额";
    replace(preview);
  });
  (adjust ? amount : reason).focus();
}
