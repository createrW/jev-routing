// “开发者看板”（开发人员 / 平台管理员）：服务器、端口与入口、并发、数据库、流量、后台任务、模型、评测、安全与配置开关
// （计划 003 的 U11，R25）。数据由服务端 5 秒缓存；看板只显示凭据“是否已配置”，从不显示值。
import { h } from "../dom.js";
import { datetime, duration, label, percent, tzNote, usd } from "../format.js";
import { isEn, joinList, t } from "../i18n.js";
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

// uptime 把秒数格式化为“x 天 y 小时 z 分”或“xd yh zm”。
export function uptime(seconds) {
  const s = Math.max(0, Math.floor(Number(seconds) || 0));
  const d = Math.floor(s / 86400);
  const hrs = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (isEn()) {
    if (d) return d + "d " + hrs + "h " + m + "m";
    if (hrs) return hrs + "h " + m + "m";
    return m + "m " + (s % 60) + "s";
  }
  if (d) return d + " 天 " + hrs + " 小时 " + m + " 分";
  if (hrs) return hrs + " 小时 " + m + " 分";
  return m + " 分 " + (s % 60) + " 秒";
}

const yes = (v) => badge(v ? t("是", "Yes") : t("否", "No"), v ? "ok" : "muted");

// scalar 把配置值转成一行文字（对象用紧凑 JSON，数组用顿号/逗号连接）。
export function scalar(v) {
  if (v === null || v === undefined || v === "") return "—";
  if (Array.isArray(v)) return joinList(v.map(scalar)) || "—";
  if (typeof v === "object") return JSON.stringify(v);
  if (typeof v === "boolean") return v ? t("是", "Yes") : t("否", "No");
  return String(v);
}

// pretty 把配置分组（对象）展开成“键: 值”的多行文字，便于在表格里换行阅读。
export function pretty(v) {
  if (v && typeof v === "object" && !Array.isArray(v)) {
    return Object.entries(v).sort((a, b) => a[0].localeCompare(b[0])).map(([k, x]) => k + ": " + scalar(x)).join("\n") || "—";
  }
  return scalar(v);
}

// pairsText 把计数对象写成“名称 数量，名称 数量”；labels 给出对应语言名，没有的保留原键。
export function pairsText(obj, labels = {}) {
  const entries = Object.entries(obj || {});
  if (!entries.length) return "—";
  return entries.map(([k, v]) => (labels[k] || k) + " " + scalar(v)).join(isEn() ? ", " : "，");
}

function driftLabels() {
  return isEn()
    ? { expired: "expired", deactivated: "deactivated", missing_vk: "missing VK", inactive_vk_for_active_grant: "inactive VK on active grant", errors: "errors" }
    : { expired: "到期", deactivated: "停用", missing_vk: "缺少 VK", inactive_vk_for_active_grant: "有效 Key 的 VK 被停用", errors: "错误" };
}
function reconLabels() {
  return isEn()
    ? {
      swept_released: "swept released", swept_usage_unknown: "swept usage_unknown", resolved_with_usage: "resolved", provisional: "provisional",
      accepted_releases: "accepted releases", evidence_mismatches: "evidence mismatches", cost_checked: "cost checked", cost_mismatches: "cost mismatches", errors: "errors",
    }
    : {
      swept_released: "清扫释放", swept_usage_unknown: "清扫标为用量未知", resolved_with_usage: "补到用量", provisional: "临时结算",
      accepted_releases: "确认释放", evidence_mismatches: "证据不匹配", cost_checked: "核对费用", cost_mismatches: "费用不一致", errors: "错误",
    };
}
function breakerMap() {
  return isEn()
    ? { closed: "Healthy (Circuit Closed)", open: "Open (Bypassing Jev)", half_open: "Half-Open (Probing)", disabled: "Disabled" }
    : { closed: "正常（熔断器闭合）", open: "熔断中（暂停调用 Jev）", half_open: "半开（试探恢复）", disabled: "未启用" };
}

function card(id, title, ...content) {
  return h("section", { class: "card", "aria-labelledby": id }, h("h2", { id }, title), ...content);
}

function serverCard(s) {
  const mem = s.memory || {};
  return card("dev-server", t("服务器", "Server"), kv([
    [t("版本", "Version"), s.version || "—"],
    ["Go", isEn() ? s.go_version + " (" + s.os + "/" + s.arch + ", " + s.cpus + " CPUs)" : s.go_version + "（" + s.os + "/" + s.arch + "，" + s.cpus + " 核）"],
    [t("启动时间", "Started At"), datetime(s.started_at) + tzNote()],
    [t("已运行", "Uptime"), uptime(s.uptime_seconds)],
    ["Goroutines", String(s.goroutines)],
    [t("内存", "Memory"), isEn()
      ? "Heap " + bytes(mem.heap_alloc_bytes) + " / Sys " + bytes(mem.sys_bytes) + ", " + mem.num_gc + " GC"
      : "堆 " + bytes(mem.heap_alloc_bytes) + " / 向系统申请 " + bytes(mem.sys_bytes) + "，GC " + mem.num_gc + " 次"],
  ]));
}

function servicesCard(s) {
  const jev = s.jev || {};
  return card("dev-services", t("端口与入口", "Endpoints & Ports"), kv([
    [t("监听地址", "Listen Address"), h("span", { class: "mono" }, s.listen || "—")],
    [t("网关", "Gateway"), h("span", { class: "mono" }, s.gateway)],
    [t("控制面", "Control Plane"), h("span", { class: "mono" }, s.control_plane)],
    [t("控制台", "Console"), h("span", { class: "mono" }, s.console)],
    [t("Bifrost 控制台", "Bifrost UI"), h("span", { class: "mono" }, s.bifrost_console)],
    [t("健康 / 就绪", "Health / Readiness"), h("span", { class: "mono" }, s.health + " · " + s.readiness)],
    ["Jev", (jev.mode || "—") + (jev.host ? (isEn() ? " (" + jev.host + ")" : "（" + jev.host + "）") : "")],
  ]),
  Object.keys(s.providers || {}).length ? table(t("provider 地址", "Provider Endpoints"), ["Provider", t("地址", "Address")], Object.entries(s.providers).map(([k, v]) => [k, h("span", { class: "mono wrap-anywhere" }, v)])) : null);
}

function concurrencyCard(c) {
  const g = c.gateway || {};
  const j = c.jev || {};
  const br = breakerMap();
  return card("dev-concurrency", t("并发", "Concurrency & Breakers"), kv([
    [t("网关在途", "Gateway In-Flight"), (g.in_flight ?? "—") + (g.capacity ? t(" / 容量 ", " / capacity ") + g.capacity : "")],
    [t("每个 Key 的上限", "Per-Key Limit"), String(c.per_key_limit ?? "—")],
    ["Jev", (br[j.state] || j.state || "—") +
      (j.max_concurrency ? t("，在途 ", ", in-flight ") + j.in_flight + " / " + j.max_concurrency : "") +
      (j.failure_threshold ? t("，连续失败 ", ", consecutive failures ") + j.consecutive_failures + t(" / 熔断阈值 ", " / threshold ") + j.failure_threshold : "")],
  ]),
  (g.top_keys || []).length ? table(t("在途最多的 Key", "Top Active Grants"), ["Grant", t("在途", "In-Flight")], g.top_keys.map((k) => [h("span", { class: "mono" }, k.grant_id), String(k.in_flight)])) : null);
}

function databaseCard(d) {
  const st = d.stats || {};
  return card("dev-db", t("数据库（SQLite）", "Database (SQLite WAL)"), kv([
    [t("路径", "Path"), h("span", { class: "mono" }, d.path || "—")],
    [t("文件 / WAL", "DB / WAL Size"), bytes(st.file_bytes) + " / " + bytes(st.wal_bytes)],
    [t("日志模式", "Journal Mode"), st.journal_mode || "—"],
    [t("页", "Pages"), isEn()
      ? st.page_count + " × " + bytes(st.page_size) + " (freelist " + st.freelist_count + ")"
      : st.page_count + " × " + bytes(st.page_size) + "（空闲 " + st.freelist_count + "）"],
    [t("迁移版本", "Schema Version"), String(st.schema_version ?? "—")],
    [t("待处理对账项", "Open Reconciliation Items"), String(st.open_reconciliation_items ?? 0)],
  ]),
  Object.keys(st.rows || {}).length ? table(t("主要表的行数", "Table Row Counts"), [t("表", "Table"), t("行数", "Rows")], countRows(st.rows)) : null);
}

function trafficBlock(title, tr) {
  if (!tr) return null;
  const sep = isEn() ? ", " : "，";
  return h("div", { class: "traffic" },
    h("h3", null, title + t("：", ": ") + tr.total + t(" 个请求", " requests")),
    kv([
      [t("网关延迟", "Gateway Latency"), isEn()
        ? "p50 " + duration(tr.latency_p50_ms) + ", p95 " + duration(tr.latency_p95_ms) + " (" + tr.latency_samples + " samples" + (tr.latency_truncated ? ", truncated" : "") + ")"
        : "p50 " + duration(tr.latency_p50_ms) + "，p95 " + duration(tr.latency_p95_ms) + "（样本 " + tr.latency_samples + (tr.latency_truncated ? "，已截断" : "") + "）"],
      [t("按结果", "By Decision"), countRows(tr.by_decision, (k) => label("decision", k)).map(([k, v]) => k + " " + v).join(sep) || "—"],
      [t("按拒绝码", "By Reject Code"), countRows(tr.by_reject_code).map(([k, v]) => k + " " + v).join(sep) || "—"],
      [t("按实际模型", "By Served Model"), countRows(tr.by_served_model).map(([k, v]) => k + " " + v).join(sep) || "—"],
      [t("按路由来源", "By Route Source"), countRows(tr.by_route_source, (k) => label("routeSource", k)).map(([k, v]) => k + " " + v).join(sep) || "—"],
    ]));
}

function jobsCard(j) {
  const r = j.robot;
  const rc = j.reconciler || {};
  const sep = isEn() ? ", " : "，";
  const pending = r ? countRows(r.pending).map(([k, v]) => k + " " + v).join(sep) || t("无", "None") : "—";
  return card("dev-jobs", t("后台任务", "Background Jobs"),
    r
      ? kv([
        [t("机器人", "Key Robot"), h("span", null, badge(r.running ? t("运行中", "Running") : t("已停止", "Stopped"), r.running ? "ok" : "danger"),
          t(" 最近循环 ", " Last loop ") + datetime(r.last_loop_at) + t("，最近清扫 ", ", sweep ") + datetime(r.last_sweep_at))],
        [t("待处理任务", "Pending Tasks"), pending +
          (r.oldest_pending_seconds ? (isEn() ? " (oldest " + uptime(r.oldest_pending_seconds) + ")" : "（最旧已等 " + uptime(r.oldest_pending_seconds) + "）") : "") +
          (r.failing ? t("，失败过 ", ", failing ") + r.failing : "")],
        [t("最近一轮开通 / 回收", "Last Provision / Revoke"), (r.last_provision || {}).issued + " / " + (r.last_provision || {}).revoked + (r.provision_error ? t("，错误：", ", err: ") + r.provision_error : "")],
        [t("最近一轮漂移检查", "Last Drift Check"), pairsText(r.last_drift, driftLabels()) + (r.drift_error ? t("，错误：", ", err: ") + r.drift_error : "")],
      ])
      : empty(t("机器人未运行。", "Key robot not running.")),
    kv([[t("对账器", "Reconciler"), rc.status === "not_run" ? t("尚未运行", "Not run yet") : datetime(rc.at) + t("，耗时 ", ", took ") + scalar(rc.duration) + (rc.error ? t("，错误：", ", err: ") + rc.error : "")],
      rc.report ? [t("最近一次结果", "Last Report"), pairsText(rc.report, reconLabels())] : null]));
}

function modelsCard(m) {
  const enabled = m.enabled || [];
  return card("dev-models", t("模型", "Model Registry"),
    enabled.length
      ? table(t("已启用的模型", "Enabled Models"), [t("模型", "Model"), t("档位", "Tier"), t("输入 / 输出（每百万 tokens）", "In / Out (per MTok)"), t("上下文", "Context"), t("能力", "Capabilities")], enabled.map((x) => [
        x.id, label("tier", x.tier), usd(x.input_micro_usd_per_mtok) + " / " + usd(x.output_micro_usd_per_mtok), String(x.context_window),
        joinList(Object.entries(x.supports || {}).filter(([, v]) => v).map(([k]) => k)) || "—"]))
      : empty(t("没有启用的模型。", "No enabled models.")),
    (m.disabled || []).length ? h("p", { class: "hint" }, t("未启用：", "Disabled: ") + scalar(m.disabled)) : null);
}

function translateEvalText(str, type) {
  if (!isEn() || !str) return str;
  if (type === "routing" && str.includes("mock provider 结果")) {
    return "Deterministic mock-provider evaluation: proves routing & ledger invariants only, not answer quality.";
  }
  if (type === "support" && str.includes("规则识别")) {
    return "Deterministic rule-based intent evaluation over embedded dataset; measures intent accuracy only.";
  }
  return str;
}

function evalsCard(e) {
  const r = e.routing || {};
  const s = e.support_intents || {};
  return card("dev-evals", t("评测", "Evaluations"),
    h("h3", null, t("路由评测", "Routing Eval")),
    r.status === "not_run" ? h("p", null, t("尚未运行（", "Not run yet ("), h("span", { class: "mono" }, "jevctl eval"), t("）。", ").")) : null,
    r.strategies
      ? table(t("各策略结果", "Strategy Comparison"), [t("策略", "Strategy"), t("请求", "Reqs"), t("准入 / 拒绝", "Admit / Reject"), t("错误", "Errors"), t("违规", "Violations"), t("不一致", "Inconsistencies"), t("费用", "Cost")], r.strategies.map((x) => [
        x.strategy, String(x.total), x.admitted + " / " + x.rejected, String(x.errors), String(x.violations), String(x.inconsistencies), usd(x.cost_micros)]))
      : null,
    (r.invalid || []).length
      ? h("div", { class: "warn-text" }, h("p", null, t("这次评测不能作为证据（约束检查是空转）：", "Non-binding run (empty constraint checks):")), h("ul", { class: "plain" }, r.invalid.map((x) => h("li", null, x))))
      : null,
    r.disclaimer ? h("p", { class: "disclaimer" }, translateEvalText(r.disclaimer, "routing")) : null,
    h("h3", null, t("问答意图识别", "Assistant Intent Eval")),
    s.status === "ok"
      ? kv([
        [t("准确率", "Accuracy"), percent(s.accuracy) + (isEn() ? " (" + s.correct + " / " + s.total + ")" : "（" + s.correct + " / " + s.total + "）")],
        [t("转人工漏判", "Missed Escalations"), String(s.handoff_missed) + " / " + s.handoff_total],
        [t("识别错误", "Misclassified"), (s.misses || []).length ? h("ul", { class: "plain" }, s.misses.map((m) => {
          const sample = isEn() && /\p{Script=Han}/u.test(String(m.text || "")) ? "[zh sample]" : m.text;
          return h("li", null, sample + t("：期望 ", ": want ") + m.want + t("，识别为 ", ", got ") + m.got);
        })) : t("无", "None")],
      ])
      : h("p", null, s.status === "not_run" ? t("尚未运行。", "Not run yet.") : t("评测失败：", "Eval error: ") + scalar(s.note)),
    s.note && s.status === "ok" ? h("p", { class: "disclaimer" }, translateEvalText(s.note, "support")) : null);
}

function securityCard(s, settings) {
  return card("dev-security", t("安全与配置", "Security & Redacted Config"),
    kv([
      [t("dev 模式", "Dev Mode"), yes(s.dev_mode)],
      [t("只监听回环地址", "Loopback Only"), yes(s.listen_loopback)],
      ["TLS", yes(s.tls)],
      [t("允许的 Host", "Allowed Hosts"), scalar(s.allowed_hosts)],
      [t("控制台 CSP", "Console CSP"), yes(s.console_csp)],
      [t("登录 token", "Principal Tokens"), isEn() ? s.principal_tokens_loaded + " loaded, " + s.principal_tokens_missing + " missing" : "已加载 " + s.principal_tokens_loaded + "，缺失 " + s.principal_tokens_missing],
      [t("Bifrost 管理凭据", "Bifrost Admin Creds"), yes(s.bifrost_admin_credential_configured)],
      [t("加密密钥", "Encryption Key"), yes(s.encryption_key_configured)],
      ["Jev API Key", yes(s.jev_api_key_configured)],
      [t("向 Jev 发送正文", "Send Content to Jev"), yes(s.jev_send_content)],
    ]),
    Object.keys(settings || {}).length
      ? table(t("配置开关（已脱敏）", "Active Settings (Redacted)"), [t("分组", "Section"), t("取值", "Values")], Object.entries(settings).sort((a, b) => a[0].localeCompare(b[0]))
        .map(([k, v]) => [h("span", { class: "mono" }, k), h("span", { class: "pre mono wrap-anywhere" }, pretty(v))]))
      : null);
}

// overviewNode 渲染整个看板；缺少的分区不显示。
export function overviewNode(o) {
  const traffic = o.traffic || {};
  return h("div", null,
    h("p", { class: "hint" }, isEn()
      ? "Snapshot at " + datetime(o.generated_at) + tzNote() + " (5s server cache)"
      : "数据生成于 " + datetime(o.generated_at) + tzNote() + "（服务端缓存 5 秒）"),
    h("div", { class: "grid" },
      o.server ? serverCard(o.server) : null,
      o.services ? servicesCard(o.services) : null,
      o.concurrency ? concurrencyCard(o.concurrency) : null,
      o.database ? databaseCard(o.database) : null),
    o.traffic ? card("dev-traffic", t("流量", "Traffic Summary"), trafficBlock(t("最近 60 分钟", "Last 60 Minutes"), traffic.last_hour), trafficBlock(t("最近 24 小时", "Last 24 Hours"), traffic.last_day)) : null,
    o.jobs ? jobsCard(o.jobs) : null,
    o.models ? modelsCard(o.models) : null,
    o.evals ? evalsCard(o.evals) : null,
    o.security ? securityCard(o.security, o.settings) : null);
}

export async function render(root, ctx) {
  const body = page(root, t("开发者看板", "Developer Overview"), t("运行状态、端口与入口、并发、数据库与后台任务。只用于开发与排障；看板不包含任何密钥或 prompt 内容。", "Runtime health, ports, concurrency breakers, SQLite WAL telemetry, and background workers. Secrets and prompts are never exposed."));
  const out = h("div");
  const refresh = h("button", { type: "button" }, t("刷新", "Refresh"));
  const load = () => withStates(out, async () => overviewNode(await ctx.api("GET", "/dev/overview")));
  refresh.addEventListener("click", () => submitGuard(refresh, load));
  body.append(h("div", { class: "toolbar" }, refresh, h("a", { href: "#/requests" }, t("请求追踪（含路由细节）", "Request Traces (Routing Details)"))), out);
  await load();
}
