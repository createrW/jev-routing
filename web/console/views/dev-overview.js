// “开发者看板”（开发人员 / 平台管理员）：服务器、端口与入口、并发、数据库、流量、后台任务、模型、评测、安全与配置开关
// （计划 003 的 U11，R25）。数据由服务端 5 秒缓存；看板只显示凭据“是否已配置”，从不显示值。
import { h } from "../dom.js";
import { datetime, duration, label, percent, tzNote, usd } from "../format.js";
import { badge, countRows, empty, kv, page, submitGuard, table, withStates } from "./common.js";

// bytes 把字节数格式化为 B / KB / MB / GB。
export function bytes(n) {
  const v = Number(n);
  if (!Number.isFinite(v) || v < 0) return "—";
  if (v < 1024) return v + " B";
  const units = ["KB", "MB", "GB", "TB"];
  let x = v / 1024;
  let i = 0;
  while (x >= 1024 && i < units.length - 1) {
    x /= 1024;
    i++;
  }
  return x.toFixed(1) + " " + units[i];
}

// uptime 把秒数格式化为“x 天 y 小时 z 分”。
export function uptime(seconds) {
  const s = Math.max(0, Math.floor(Number(seconds) || 0));
  const d = Math.floor(s / 86400);
  const hrs = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d) return d + " 天 " + hrs + " 小时 " + m + " 分";
  if (hrs) return hrs + " 小时 " + m + " 分";
  return m + " 分 " + (s % 60) + " 秒";
}

const yes = (v) => badge(v ? "是" : "否", v ? "ok" : "muted");

// scalar 把配置值转成一行文字（对象用紧凑 JSON，数组用顿号连接）。
export function scalar(v) {
  if (v === null || v === undefined || v === "") return "—";
  if (Array.isArray(v)) return v.map(scalar).join("、") || "—";
  if (typeof v === "object") return JSON.stringify(v);
  if (typeof v === "boolean") return v ? "是" : "否";
  return String(v);
}

// pretty 把配置分组（对象）展开成“键: 值”的多行文字，便于在表格里换行阅读。
export function pretty(v) {
  if (v && typeof v === "object" && !Array.isArray(v)) {
    return Object.entries(v).sort((a, b) => a[0].localeCompare(b[0])).map(([k, x]) => k + ": " + scalar(x)).join("\n") || "—";
  }
  return scalar(v);
}

// pairsText 把计数对象写成“名称 数量，名称 数量”；labels 给出中文名，没有的保留原键。
export function pairsText(obj, labels = {}) {
  const entries = Object.entries(obj || {});
  if (!entries.length) return "—";
  return entries.map(([k, v]) => (labels[k] || k) + " " + scalar(v)).join("，");
}

const DRIFT_LABELS = { expired: "到期", deactivated: "停用", missing_vk: "缺少 VK", inactive_vk_for_active_grant: "有效 Key 的 VK 被停用", errors: "错误" };
const RECON_LABELS = {
  swept_released: "清扫释放", swept_usage_unknown: "清扫标为用量未知", resolved_with_usage: "补到用量", provisional: "临时结算",
  accepted_releases: "确认释放", evidence_mismatches: "证据不匹配", cost_checked: "核对费用", cost_mismatches: "费用不一致", errors: "错误",
};
const BREAKER = { closed: "正常（熔断器闭合）", open: "熔断中（暂停调用 Jev）", half_open: "半开（试探恢复）", disabled: "未启用" };

function card(id, title, ...content) {
  return h("section", { class: "card", "aria-labelledby": id }, h("h2", { id }, title), ...content);
}

function serverCard(s) {
  const mem = s.memory || {};
  return card("dev-server", "服务器", kv([
    ["版本", s.version || "—"],
    ["Go", s.go_version + "（" + s.os + "/" + s.arch + "，" + s.cpus + " 核）"],
    ["启动时间", datetime(s.started_at) + tzNote()],
    ["已运行", uptime(s.uptime_seconds)],
    ["goroutine", String(s.goroutines)],
    ["内存", "堆 " + bytes(mem.heap_alloc_bytes) + " / 向系统申请 " + bytes(mem.sys_bytes) + "，GC " + mem.num_gc + " 次"],
  ]));
}

function servicesCard(s) {
  const jev = s.jev || {};
  return card("dev-services", "端口与入口", kv([
    ["监听地址", h("span", { class: "mono" }, s.listen || "—")],
    ["网关", h("span", { class: "mono" }, s.gateway)],
    ["控制面", h("span", { class: "mono" }, s.control_plane)],
    ["控制台", h("span", { class: "mono" }, s.console)],
    ["Bifrost 控制台", h("span", { class: "mono" }, s.bifrost_console)],
    ["健康 / 就绪", h("span", { class: "mono" }, s.health + " · " + s.readiness)],
    ["Jev", (jev.mode || "—") + (jev.host ? "（" + jev.host + "）" : "")],
  ]),
  Object.keys(s.providers || {}).length ? table("provider 地址", ["provider", "地址"], Object.entries(s.providers).map(([k, v]) => [k, h("span", { class: "mono wrap-anywhere" }, v)])) : null);
}

function concurrencyCard(c) {
  const g = c.gateway || {};
  const j = c.jev || {};
  return card("dev-concurrency", "并发", kv([
    ["网关在途", (g.in_flight ?? "—") + (g.capacity ? " / 容量 " + g.capacity : "")],
    ["每个 Key 的上限", String(c.per_key_limit ?? "—")],
    ["Jev", (BREAKER[j.state] || j.state || "—") + (j.max_concurrency ? "，在途 " + j.in_flight + " / " + j.max_concurrency : "") +
      (j.failure_threshold ? "，连续失败 " + j.consecutive_failures + " / 熔断阈值 " + j.failure_threshold : "")],
  ]),
  (g.top_keys || []).length ? table("在途最多的 Key", ["grant", "在途"], g.top_keys.map((k) => [h("span", { class: "mono" }, k.grant_id), String(k.in_flight)])) : null);
}

function databaseCard(d) {
  const st = d.stats || {};
  return card("dev-db", "数据库（SQLite）", kv([
    ["路径", h("span", { class: "mono" }, d.path || "—")],
    ["文件 / WAL", bytes(st.file_bytes) + " / " + bytes(st.wal_bytes)],
    ["日志模式", st.journal_mode || "—"],
    ["页", st.page_count + " × " + bytes(st.page_size) + "（空闲 " + st.freelist_count + "）"],
    ["迁移版本", String(st.schema_version ?? "—")],
    ["待处理对账项", String(st.open_reconciliation_items ?? 0)],
  ]),
  Object.keys(st.rows || {}).length ? table("主要表的行数", ["表", "行数"], countRows(st.rows)) : null);
}

function trafficBlock(title, t) {
  if (!t) return null;
  return h("div", { class: "traffic" },
    h("h3", null, title + "：" + t.total + " 个请求"),
    kv([
      ["网关延迟", "p50 " + duration(t.latency_p50_ms) + "，p95 " + duration(t.latency_p95_ms) + "（样本 " + t.latency_samples + (t.latency_truncated ? "，已截断" : "") + "）"],
      ["按结果", countRows(t.by_decision, (k) => label("decision", k)).map(([k, v]) => k + " " + v).join("，") || "—"],
      ["按拒绝码", countRows(t.by_reject_code).map(([k, v]) => k + " " + v).join("，") || "—"],
      ["按实际模型", countRows(t.by_served_model).map(([k, v]) => k + " " + v).join("，") || "—"],
      ["按路由来源", countRows(t.by_route_source, (k) => label("routeSource", k)).map(([k, v]) => k + " " + v).join("，") || "—"],
    ]));
}

function jobsCard(j) {
  const r = j.robot;
  const rc = j.reconciler || {};
  const pending = r ? countRows(r.pending).map(([k, v]) => k + " " + v).join("，") || "无" : "—";
  return card("dev-jobs", "后台任务",
    r
      ? kv([
        ["机器人", h("span", null, badge(r.running ? "运行中" : "已停止", r.running ? "ok" : "danger"), " 最近循环 " + datetime(r.last_loop_at) + "，最近清扫 " + datetime(r.last_sweep_at))],
        ["待处理任务", pending + (r.oldest_pending_seconds ? "（最旧已等 " + uptime(r.oldest_pending_seconds) + "）" : "") + (r.failing ? "，失败过 " + r.failing : "")],
        ["最近一轮开通 / 回收", (r.last_provision || {}).issued + " / " + (r.last_provision || {}).revoked + (r.provision_error ? "，错误：" + r.provision_error : "")],
        ["最近一轮漂移检查", pairsText(r.last_drift, DRIFT_LABELS) + (r.drift_error ? "，错误：" + r.drift_error : "")],
      ])
      : empty("机器人未运行。"),
    kv([["对账器", rc.status === "not_run" ? "尚未运行" : datetime(rc.at) + "，耗时 " + scalar(rc.duration) + (rc.error ? "，错误：" + rc.error : "")],
      rc.report ? ["最近一次结果", pairsText(rc.report, RECON_LABELS)] : null]));
}

function modelsCard(m) {
  const enabled = m.enabled || [];
  return card("dev-models", "模型",
    enabled.length
      ? table("已启用的模型", ["模型", "档位", "输入 / 输出（每百万 tokens）", "上下文", "能力"], enabled.map((x) => [
        x.id, label("tier", x.tier), usd(x.input_micro_usd_per_mtok) + " / " + usd(x.output_micro_usd_per_mtok), String(x.context_window),
        Object.entries(x.supports || {}).filter(([, v]) => v).map(([k]) => k).join("、") || "—"]))
      : empty("没有启用的模型。"),
    (m.disabled || []).length ? h("p", { class: "hint" }, "未启用：" + scalar(m.disabled)) : null);
}

function evalsCard(e) {
  const r = e.routing || {};
  const s = e.support_intents || {};
  return card("dev-evals", "评测",
    h("h3", null, "路由评测"),
    r.status === "not_run" ? h("p", null, "尚未运行（", h("span", { class: "mono" }, "jevctl eval"), "）。") : null,
    r.strategies
      ? table("各策略结果", ["策略", "请求", "准入 / 拒绝", "错误", "违规", "不一致", "费用"], r.strategies.map((x) => [
        x.strategy, String(x.total), x.admitted + " / " + x.rejected, String(x.errors), String(x.violations), String(x.inconsistencies), usd(x.cost_micros)]))
      : null,
    (r.invalid || []).length
      ? h("div", { class: "warn-text" }, h("p", null, "这次评测不能作为证据（约束检查是空转）："), h("ul", { class: "plain" }, r.invalid.map((x) => h("li", null, x))))
      : null,
    r.disclaimer ? h("p", { class: "disclaimer" }, r.disclaimer) : null,
    h("h3", null, "问答意图识别"),
    s.status === "ok"
      ? kv([
        ["准确率", percent(s.accuracy) + "（" + s.correct + " / " + s.total + "）"],
        ["转人工漏判", String(s.handoff_missed) + " / " + s.handoff_total],
        ["识别错误", (s.misses || []).length ? h("ul", { class: "plain" }, s.misses.map((m) => h("li", null, m.text + "：期望 " + m.want + "，识别为 " + m.got))) : "无"],
      ])
      : h("p", null, s.status === "not_run" ? "尚未运行。" : "评测失败：" + scalar(s.note)),
    s.note && s.status === "ok" ? h("p", { class: "disclaimer" }, s.note) : null);
}

function securityCard(s, settings) {
  return card("dev-security", "安全与配置",
    kv([
      ["dev 模式", yes(s.dev_mode)],
      ["只监听回环地址", yes(s.listen_loopback)],
      ["TLS", yes(s.tls)],
      ["允许的 Host", scalar(s.allowed_hosts)],
      ["控制台 CSP", yes(s.console_csp)],
      ["登录 token", "已加载 " + s.principal_tokens_loaded + "，缺失 " + s.principal_tokens_missing],
      ["Bifrost 管理凭据", yes(s.bifrost_admin_credential_configured)],
      ["加密密钥", yes(s.encryption_key_configured)],
      ["Jev API Key", yes(s.jev_api_key_configured)],
      ["向 Jev 发送正文", yes(s.jev_send_content)],
    ]),
    Object.keys(settings || {}).length
      ? table("配置开关（已脱敏）", ["分组", "取值"], Object.entries(settings).sort((a, b) => a[0].localeCompare(b[0]))
        .map(([k, v]) => [h("span", { class: "mono" }, k), h("span", { class: "pre mono wrap-anywhere" }, pretty(v))]))
      : null);
}

// overviewNode 渲染整个看板；缺少的分区不显示。
export function overviewNode(o) {
  const traffic = o.traffic || {};
  return h("div", null,
    h("p", { class: "hint" }, "数据生成于 " + datetime(o.generated_at) + tzNote() + "（服务端缓存 5 秒）"),
    h("div", { class: "grid" },
      o.server ? serverCard(o.server) : null,
      o.services ? servicesCard(o.services) : null,
      o.concurrency ? concurrencyCard(o.concurrency) : null,
      o.database ? databaseCard(o.database) : null),
    o.traffic ? card("dev-traffic", "流量", trafficBlock("最近 60 分钟", traffic.last_hour), trafficBlock("最近 24 小时", traffic.last_day)) : null,
    o.jobs ? jobsCard(o.jobs) : null,
    o.models ? modelsCard(o.models) : null,
    o.evals ? evalsCard(o.evals) : null,
    o.security ? securityCard(o.security, o.settings) : null);
}

export async function render(root, ctx) {
  const body = page(root, "开发者看板", "运行状态、端口与入口、并发、数据库与后台任务。只用于开发与排障；看板不包含任何密钥或 prompt 内容。");
  const out = h("div");
  const refresh = h("button", { type: "button" }, "刷新");
  const load = () => withStates(out, async () => overviewNode(await ctx.api("GET", "/dev/overview")));
  refresh.addEventListener("click", () => submitGuard(refresh, load));
  body.append(h("div", { class: "toolbar" }, refresh, h("a", { href: "#/requests" }, "请求追踪（含路由细节）")), out);
  await load();
}
