// 请求详情：结果的白话解释、目标与实际服务模型、attempts、耗时、费用与结算状态；
// 路由来源与原因、Jev 答案、候选与排除原因、fallback 链与路由费用只对开发人员与平台管理员返回（KTD10），
// 服务端没有返回这些字段时整块不显示。Bifrost 日志链接同理由服务端按角色决定是否返回。
import { h } from "../dom.js";
import { costText, datetime, duration, exclusionReason, label, percent, settlement, tokens, tzNote, usd } from "../format.js";
import { badge, page, table, withStates } from "./common.js";

const STAGE_LABELS = {
  auth_ms: "鉴权",
  auth: "鉴权",
  route_ms: "路由",
  route: "路由",
  jev_ms: "Jev 分类",
  jev: "Jev 分类",
  admit_ms: "准入预留",
  admit: "准入预留",
  upstream_ms: "上游调用",
  upstream: "上游调用",
  ttft_ms: "首 token",
  ttft: "首 token",
  settle_ms: "结算",
  settle: "结算",
  total_ms: "总计",
  total: "总计",
};

function parseStageTimings(detail, t) {
  let raw = detail.stage_timings ?? t.stage_timings ?? t.stage_timings_json ?? null;
  if (typeof raw === "string") {
    try {
      raw = JSON.parse(raw);
    } catch {
      raw = null;
    }
  }
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return [];
  return Object.entries(raw)
    .filter(([, v]) => v !== null && v !== undefined && !Number.isNaN(Number(v)))
    .map(([k, v]) => ({ key: k, label: STAGE_LABELS[k] || k, ms: Number(v), text: duration(Number(v)) }));
}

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
    (excludedByReason[key] = excludedByReason[key] || []).push(e.model + (e.detail ? "（" + e.detail + "）" : ""));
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
  const showRouting = Boolean(t.route_source || t.strategy || t.route_reason || detail.candidates || detail.jev);
  return {
    id: t.jev_request_id,
    showRouting,
    explanation: t.explanation && typeof t.explanation === "object" ? { title: t.explanation.title || "", text: t.explanation.text || "" } : null,
    canListAll: Boolean(me && Array.isArray(me.capabilities) && me.capabilities.includes("requests")),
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
    attempts: (detail.attempts || []).map((a) => {
      const attemptCostUnknown = Boolean(a.cost_unknown || a.pricing_known === false || a.pricing_known === 0);
      return {
        no: a.attempt_no,
        model: a.model,
        connectionId: a.connection_id || null,
        usage: label("usage", a.usage_state),
        estimated: a.usage_state === "ambiguous" || a.usage_estimated,
        outcome: a.outcome || "—",
        status: a.status_code ?? "—",
        tokens: a.prompt_tokens !== null && a.prompt_tokens !== undefined ? tokens(a.prompt_tokens) + " 输入 / " + tokens(a.completion_tokens) + " 输出" : "—",
        delivered: a.delivered_output_tokens_est !== null && a.delivered_output_tokens_est !== undefined ? "已交付约 " + tokens(a.delivered_output_tokens_est) : "",
        cost: costText(a.cost_micros, attemptCostUnknown),
        costUnknown: attemptCostUnknown,
        logUrl: a.bifrost_log_url || null,
      };
    }),
    connectionId: t.connection_id || null,
    costUnknown: Boolean(t.cost_unknown),
    stageTimings: parseStageTimings(detail, t),
    latency: duration(t.latency_ms),
    ttft: duration(t.ttft_ms),
    cost: costText(t.cost_micros, Boolean(t.cost_unknown)),
    reserve: usd(detail.reservation ? detail.reservation.reserve_micros : detail.reserve_micros),
    settlement: s,
    routingCost: usd(detail.routing_cost_micros),
    receivedAt: datetime(t.received_at),
    stream: t.stream ? "流式" : "非流式",
  };
}

// attemptsTable 列出每次实际调用；服务端只对 AI 管理员、开发人员与平台管理员返回 Bifrost 日志链接，没有链接时不显示这一列。
function attemptsTable(attempts) {
  const withLogs = attempts.some((a) => a.logUrl);
  const cols = ["#", "模型", "usage", "结果", "用量（tokens）", "费用", ...(withLogs ? ["Bifrost 日志"] : [])];
  return table("每次实际调用", cols, attempts.map((a) => [String(a.no), a.model, h("span", null, a.usage, a.estimated ? badge("估算", "warn") : null),
    a.outcome + " / " + a.status, [a.tokens, a.delivered ? h("br") : null, a.delivered], a.cost,
    ...(withLogs ? [a.logUrl ? h("a", { href: a.logUrl, target: "_blank", rel: "noopener noreferrer" }, "打开 Bifrost 日志") : "—"] : [])]));
}

export async function render(root, ctx) {
  const id = ctx.params.id;
  const body = page(root, "请求详情", "请求 " + id);
  await withStates(body, async () => {
    const vm = traceViewModel(await ctx.api("GET", "/requests/" + encodeURIComponent(id)), ctx.me);
    const dl = (pairs) => h("dl", { class: "kv" }, pairs.filter(Boolean).map(([k, v]) => [h("dt", null, k), h("dd", null, v)]));
    return h("div", null,
      h("p", null, vm.canListAll ? h("a", { href: "#/requests" }, "← 返回请求列表") : h("a", { href: "#/me/calls" }, "← 返回我的请求")),
      vm.explanation
        ? h("section", { class: "card explain", "aria-labelledby": "explain-h" }, h("h2", { id: "explain-h" }, vm.explanation.title || "结果说明"),
          h("p", { class: "pre" }, vm.explanation.text))
        : null,
      h("section", { class: "card", "aria-labelledby": "route-h" }, h("h2", { id: "route-h" }, vm.showRouting ? "路由" : "请求"),
        dl([
          ["决策", vm.decision],
          vm.showRouting ? ["路由原因", vm.routeText] : null,
          ["请求的模型", vm.requested],
          ["目标模型", vm.target],
          ["实际服务模型", vm.served],
          vm.connectionId ? ["BYOK 连接 ID", h("span", { class: "mono" }, vm.connectionId)] : null,
          vm.showRouting ? ["fallback 链", vm.fallbacks.length ? vm.fallbacks.join(" → ") : "无"] : null,
          ["接收时间", vm.receivedAt + tzNote() + "（" + vm.stream + "）"],
        ])),
      h("section", { class: "card", "aria-labelledby": "cost-h" }, h("h2", { id: "cost-h" }, "耗时与费用"),
        dl([
          ["总耗时", vm.latency],
          ["首个 token", vm.ttft],
          vm.stageTimings.length
            ? ["分阶段耗时", h("span", { class: "mono" }, vm.stageTimings.map((st) => st.label + " " + st.text).join(" · "))]
            : null,
          ["费用", h("span", null, vm.costUnknown ? "成本未知（未配置单价）" : vm.cost, " ", vm.costUnknown ? badge("未配置单价", "warn") : null, " ", badge(vm.settlement.text, vm.settlement.tone))],
          ["结算说明", vm.settlement.hint || "—"],
          ["准入时冻结（最坏情况）", vm.reserve],
          vm.showRouting ? ["路由费用（平台承担）", vm.routingCost] : null,
        ])),
      !vm.showRouting ? null : vm.jev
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
      !vm.showRouting ? null : h("section", { "aria-labelledby": "cand-h" }, h("h2", { id: "cand-h" }, "候选与排除原因"),
        vm.candidates.length
          ? table("可行候选（按选择顺序）", ["模型", "档位", "冻结额", "fallback"], vm.candidates.map((c) => [c.model, c.tier, c.reserve, c.fallbacks]))
          : h("p", { class: "hint" }, "没有可行候选"),
        Object.keys(vm.excludedByReason).length
          ? h("ul", { class: "excluded" }, Object.entries(vm.excludedByReason).map(([reason, models]) => h("li", null, reason + "：" + models.join("、"))))
          : null),
      h("section", { "aria-labelledby": "att-h" }, h("h2", { id: "att-h" }, "Attempts"),
        vm.attempts.length ? attemptsTable(vm.attempts) : h("p", { class: "hint" }, "没有发生调用（例如在准入阶段被拒绝）")));
  });
}
