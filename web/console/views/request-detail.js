// 请求详情：路由来源与原因、Jev 答案、候选与排除原因、目标与实际服务模型、fallback、attempts、耗时、费用与结算状态。
import { h } from "../dom.js";
import { datetime, duration, exclusionReason, label, percent, settlement, tokens, usd } from "../format.js";
import { badge, page, table, withStates } from "./common.js";

export const JEV_DISCLAIMER =
  "Jev 给出的是意图分类的概率，不等于“便宜模型能答对”的概率；档位映射未经离线评测校准。mock 结果只证明工程行为，不代表回答质量。";

// traceViewModel 由追踪详情 JSON 生成展示用的数据（纯函数）。
export function traceViewModel(detail, me) {
  const t = detail.trace;
  const cand = detail.candidates || {};
  // capability_floor：期望档位及以下没有可服务的模型，生效档位被提高（计划 2026-11-27-002）。旧追踪没有该键。
  const floor = cand.capability_floor && typeof cand.capability_floor === "object" ? cand.capability_floor : null;
  const excludedByReason = {};
  for (const e of cand.excluded || []) {
    // 提高之后，高于生效档位的模型仍被排除；此时“禁止升级”与“已提高”并列会让人误读，改用相对下限档位的说法。
    const aboveFloor = floor !== null && e.reason === "cost_ceiling/above_desired_tier";
    const key = aboveFloor ? "高于能力下限档位（不再升档）" : exclusionReason(e.reason);
    (excludedByReason[key] = excludedByReason[key] || []).push(e.model + (!aboveFloor && e.detail ? "（" + e.detail + "）" : ""));
  }
  const floorText = floor
    ? "能力下限：" +
      (Array.isArray(floor.capabilities) && floor.capabilities.length
        ? label("tier", floor.from_tier) + "及以下没有满足要求的模型（" + floor.capabilities.map((c) => exclusionReason(c)).join("、") + "）"
        : "期望档位及以下没有 Key 范围内的模型") +
      "，已提高到" + label("tier", floor.to_tier)
    : "";
  const jev = detail.jev && typeof detail.jev === "object" ? detail.jev : null;
  const routeText = (() => {
    const src = label("routeSource", t.route_source);
    if (t.decision === "rejected") return "已拒绝：" + (t.reject_code || "—") + (floorText ? " · " + floorText : "");
    const parts = [src];
    if (t.route_reason) parts.push(t.route_reason);
    if (t.desired_tier) parts.push("期望档位 " + label("tier", t.desired_tier));
    if (floorText) parts.push(floorText);
    // budget_downgrade 表示选中的档位低于期望档位；原因可能是范围、能力或预算，见排除列表。
    if (cand.budget_downgrade) parts.push("已降到低于期望的档位（原因见排除列表）");
    return parts.join(" · ");
  })();
  const s = settlement(detail.reservation ? detail.reservation.state : t.settlement_state);
  const operator = me.role === "ops" || me.role === "admin";
  return {
    id: t.jev_request_id,
    decision: label("decision", t.decision),
    routeText,
    requested: t.requested_model || "—",
    target: t.target_model || "—",
    served: t.served_model || "—",
    fallbacks: Array.isArray(t.fallbacks) ? t.fallbacks : [],
    candidates: (cand.candidates || []).map((c) => ({ model: c.model, tier: label("tier", c.tier), reserve: usd(c.reserve_micros), fallbacks: (c.fallbacks || []).join(" → ") || "—" })),
    excludedByReason,
    jev: jev
      ? {
        mode: jev.mode,
        taskType: jev.task_type || "—",
        probability: jev.task_probability !== undefined ? percent(jev.task_probability) : "—",
        threshold: jev.threshold !== undefined ? percent(jev.threshold) : "—",
        complexity: jev.complexity_score !== undefined ? String(jev.complexity_score) : "—",
        mappedTier: label("tier", jev.mapped_tier),
        error: jev.error || "",
        latency: duration(jev.latency_ms),
      }
      : null,
    disclaimer: JEV_DISCLAIMER,
    attempts: (detail.attempts || []).map((a) => ({
      no: a.attempt_no,
      model: a.model,
      usage: label("usage", a.usage_state),
      estimated: a.usage_state === "ambiguous" || a.usage_estimated,
      outcome: a.outcome || "—",
      status: a.status_code ?? "—",
      tokens: a.prompt_tokens !== null && a.prompt_tokens !== undefined ? tokens(a.prompt_tokens) + " 输入 / " + tokens(a.completion_tokens) + " 输出" : "—",
      delivered: a.delivered_output_tokens_est !== null && a.delivered_output_tokens_est !== undefined ? "已交付约 " + tokens(a.delivered_output_tokens_est) : "",
      cost: usd(a.cost_micros),
      logUrl: operator && a.bifrost_log_url ? a.bifrost_log_url : null,
    })),
    latency: duration(t.latency_ms),
    ttft: duration(t.ttft_ms),
    cost: usd(t.cost_micros),
    reserve: usd(detail.reservation ? detail.reservation.reserve_micros : detail.reserve_micros),
    settlement: s,
    routingCost: usd(detail.routing_cost_micros),
    receivedAt: datetime(t.received_at),
    stream: t.stream ? "流式" : "非流式",
  };
}

export async function render(root, ctx) {
  const id = ctx.params.id;
  const body = page(root, "请求详情", "请求 " + id);
  await withStates(body, async () => {
    const vm = traceViewModel(await ctx.api("GET", "/requests/" + encodeURIComponent(id)), ctx.me);
    const dl = (pairs) => h("dl", { class: "kv" }, pairs.map(([k, v]) => [h("dt", null, k), h("dd", null, v)]));
    return h("div", null,
      h("p", null, h("a", { href: "#/requests" }, "← 返回请求列表")),
      h("section", { class: "card", "aria-labelledby": "route-h" }, h("h2", { id: "route-h" }, "路由"),
        dl([
          ["决策", vm.decision],
          ["路由原因", vm.routeText],
          ["请求的模型", vm.requested],
          ["目标模型", vm.target],
          ["实际服务模型", vm.served],
          ["fallback 链", vm.fallbacks.length ? vm.fallbacks.join(" → ") : "无"],
          ["接收时间", vm.receivedAt + "（" + vm.stream + "）"],
        ])),
      h("section", { class: "card", "aria-labelledby": "cost-h" }, h("h2", { id: "cost-h" }, "耗时与费用"),
        dl([
          ["总耗时", vm.latency],
          ["首个 token", vm.ttft],
          ["费用", h("span", null, vm.cost, " ", badge(vm.settlement.text, vm.settlement.tone))],
          ["结算说明", vm.settlement.hint || "—"],
          ["准入时冻结（最坏情况）", vm.reserve],
          ["路由费用（平台承担）", vm.routingCost],
        ])),
      vm.jev
        ? h("section", { class: "card", "aria-labelledby": "jev-h" }, h("h2", { id: "jev-h" }, "Jev 分类"),
          dl([
            ["模式", vm.jev.mode],
            ["任务类型", vm.jev.taskType],
            ["该类型的概率", vm.jev.probability + "（阈值 " + vm.jev.threshold + "）"],
            ["复杂度", vm.jev.complexity],
            ["映射档位", vm.jev.mappedTier],
            ["Jev 耗时", vm.jev.latency],
            ["错误", vm.jev.error || "无"],
          ]),
          h("p", { class: "disclaimer" }, vm.disclaimer))
        : h("p", { class: "disclaimer" }, vm.disclaimer),
      h("section", { "aria-labelledby": "cand-h" }, h("h2", { id: "cand-h" }, "候选与排除原因"),
        vm.candidates.length
          ? table("可行候选（按选择顺序）", ["模型", "档位", "冻结额", "fallback"], vm.candidates.map((c) => [c.model, c.tier, c.reserve, c.fallbacks]))
          : h("p", { class: "hint" }, "没有可行候选"),
        Object.keys(vm.excludedByReason).length
          ? h("ul", { class: "excluded" }, Object.entries(vm.excludedByReason).map(([reason, models]) => h("li", null, reason + "：" + models.join("、"))))
          : null),
      h("section", { "aria-labelledby": "att-h" }, h("h2", { id: "att-h" }, "Attempts"),
        vm.attempts.length
          ? table("每次实际调用", ["#", "模型", "usage", "结果", "用量（tokens）", "费用", "Bifrost 日志"],
            vm.attempts.map((a) => [String(a.no), a.model, h("span", null, a.usage, a.estimated ? badge("估算", "warn") : null),
              a.outcome + " / " + a.status, [a.tokens, a.delivered ? h("br") : null, a.delivered], a.cost,
              a.logUrl ? h("a", { href: a.logUrl, target: "_blank", rel: "noopener noreferrer" }, "打开 Bifrost 日志") : "—"]))
          : h("p", { class: "hint" }, "没有发生调用（例如在准入阶段被拒绝）")));
  });
}
