#!/usr/bin/env node
// Deterministic capture script for all 26 English console screenshots (docs/img/en/*.png).
// Starts isolated mockllm + jevgw with config/jev.en.example.yaml, seeds consistent multi-role & BYOK state,
// launches headless Google Chrome via DevTools Protocol, verifies zero Han characters on every rendered page,
// and captures retina PNGs without modifying or touching .devenv/run/.

import assert from "node:assert/strict";
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";

const REPO_ROOT = path.resolve(import.meta.dirname, "../..");
const OUT_DIR = path.join(REPO_ROOT, "docs/img/en");
const RUN_DIR = path.join(REPO_ROOT, ".devenv/run-en-shots");
const CHROME_BIN = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome";
const GW_PORT = Number(process.env.JEV_SHOTS_PORT || 18992);
const MOCK_PORT = 18080; // Matches config/models.yaml mockllm base_url
const GW_BASE = `http://127.0.0.1:${GW_PORT}`;

const log = (msg) => process.stdout.write(`[en-shots] ${msg}\n`);

function run(cmd, args, envExtra = {}) {
  return execFileSync(cmd, args, {
    cwd: REPO_ROOT,
    env: { ...process.env, ...envExtra },
    encoding: "utf8",
  });
}

function parseSecrets(filePath) {
  const out = {};
  for (const line of fs.readFileSync(filePath, "utf8").split(/\r?\n/)) {
    const idx = line.indexOf("=");
    if (idx > 0) out[line.slice(0, idx)] = line.slice(idx + 1);
  }
  return out;
}

async function waitHTTP(url, expectStatus = 200, timeoutMs = 30000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const resp = await fetch(url);
      if (resp.status === expectStatus) return true;
    } catch {
      // retry
    }
    await delay(250);
  }
  throw new Error(`Timed out waiting for ${url} == ${expectStatus}`);
}

async function api(token, method, p, body, extraHeaders = {}) {
  const resp = await fetch(`${GW_BASE}/jev/api/v1${p}`, {
    method,
    headers: {
      Authorization: `Bearer ${token}`,
      "Accept-Language": "en",
      ...(body !== undefined ? { "Content-Type": "application/json" } : {}),
      ...(method !== "GET" ? { "Idempotency-Key": crypto.randomUUID() } : {}),
      ...extraHeaders,
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await resp.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    // non-json
  }
  if (!resp.ok) {
    const err = new Error(`${method} ${p} -> HTTP ${resp.status}: ${text}`);
    err.status = resp.status;
    err.body = json;
    throw err;
  }
  return json;
}

async function infer(key, body, extraHeaders = {}) {
  const resp = await fetch(`${GW_BASE}/v1/chat/completions`, {
    method: "POST",
    headers: {
      Authorization: `Bearer ${key}`,
      "Content-Type": "application/json",
      ...extraHeaders,
    },
    body: JSON.stringify(body),
  });
  const text = await resp.text();
  return {
    status: resp.status,
    requestId: resp.headers.get("x-jev-request-id") || "",
    served: resp.headers.get("x-jev-served-model") || "",
    routeSource: resp.headers.get("x-jev-route-source") || "",
    text,
  };
}

class CDPClient {
  constructor(wsUrl) {
    this.ws = new WebSocket(wsUrl);
    this.nextId = 1;
    this.pending = new Map();
  }
  async connect() {
    await new Promise((resolve, reject) => {
      this.ws.addEventListener("open", resolve, { once: true });
      this.ws.addEventListener("error", reject, { once: true });
    });
    this.ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(String(ev.data));
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(`${msg.error.message} (${msg.error.code})`));
        else resolve(msg.result);
      }
    });
  }
  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async evalJS(expression) {
    const res = await this.send("Runtime.evaluate", {
      expression,
      awaitPromise: true,
      returnByValue: true,
    });
    if (res.exceptionDetails) {
      throw new Error("JS exception: " + JSON.stringify(res.exceptionDetails));
    }
    return res.result ? res.result.value : undefined;
  }
  close() {
    try { this.ws.close(); } catch {}
  }
}

async function seedDemoData(tok) {
  log("Seeding English enterprise & BYOK dataset...");
  // Reveal Alice's default key twice so audit trail shows recent reveals.
  const aliceKeysRes = await api(tok.ALICE, "GET", "/me/keys");
  const aliceDefault = aliceKeysRes.items.find((k) => k.kind === "default" && k.effective_status === "active");
  assert.ok(aliceDefault, "alice default key missing");
  const aliceKeyPlain = (await api(tok.ALICE, "POST", `/grants/${aliceDefault.id}/reveal`)).key;
  await api(tok.ALICE, "POST", `/grants/${aliceDefault.id}/reveal`);

  // Alice Tier-1 temporary quota boost: +$5/day * 2 days ($30 total limit).
  const aliceRaise = await api(tok.ALICE, "POST", "/approval-requests", {
    kind: "quota_increase",
    payload: { extra_micros_per_day: 5_000_000, days: 2 },
    reason: "Load testing BYOK streaming endpoints",
  });
  await api(tok.ERIN, "POST", `/approval-requests/${aliceRaise.id}/approve`, { step: 0, comment: "Approved for sprint load test" });

  // Alice settled usage (~$12.50) using large deterministic prompt + 1024 output tokens (~$0.122/call).
  const padPrompt = "Architecture telemetry context block. ".repeat(2200) + "Summarize in one sentence. [[mock:tokens=1024]]";
  const batchRun = async (key, count, concurrency = 10) => {
    let idx = 0;
    const workers = Array.from({ length: concurrency }, async () => {
      while (idx < count) {
        idx++;
        await infer(key, {
          model: "mockllm/strong-pro",
          max_tokens: 1024,
          messages: [{ role: "user", content: padPrompt }],
        });
      }
    });
    await Promise.all(workers);
  };
  await batchRun(aliceKeyPlain, 102, 10);

  // Alice 1 usage_unknown hold + 1 normal auto call.
  await infer(aliceKeyPlain, {
    model: "mockllm/std-plus",
    messages: [{ role: "user", content: "Summarize failover ledger invariants [[mock:no_usage]]" }],
  });
  await infer(aliceKeyPlain, {
    model: "auto",
    messages: [{ role: "user", content: "Rewrite this concise release note cleanly." }],
  });

  // Carol exhausts her $25.00 daily quota to ~$24.99 (< 450 micro-USD left) and triggers a 402 daily_quota_exhausted rejection.
  const carolKeysRes = await api(tok.CAROL, "GET", "/me/keys");
  const carolDefault = carolKeysRes.items.find((k) => k.kind === "default" && k.effective_status === "active");
  const carolKeyPlain = (await api(tok.CAROL, "POST", `/grants/${carolDefault.id}/reveal`)).key;
  await batchRun(carolKeyPlain, 200, 10);
  const q0 = await api(tok.CAROL, "GET", "/me/quota");
  const q0Quota = q0.quota || q0;
  log(`Carol after batch 200: settled=${q0Quota.settled_micros} rem=${q0Quota.remaining_micros}`);
  let carolRej = null;
  for (let i = 0; i < 120; i++) {
    const qResp = await api(tok.CAROL, "GET", "/me/quota");
    const q = qResp.quota || qResp;
    const rem = Number(q.remaining_micros || 0);
    if (rem > 140_000) {
      const r = await infer(carolKeyPlain, {
        model: "mockllm/strong-pro",
        max_tokens: 1024,
        messages: [{ role: "user", content: padPrompt }],
      });
      if (i % 10 === 0 || r.status !== 200) log(`Carol step ${i} rem=${rem} status=${r.status}`);
    } else if (rem > 25_000) {
      const r = await infer(carolKeyPlain, {
        model: "mockllm/strong-pro",
        max_tokens: 1024,
        messages: [{ role: "user", content: "Compute ablation step. [[mock:tokens=1024]]" }],
      });
      if (i % 10 === 0 || r.status !== 200) log(`Carol step ${i} rem=${rem} status=${r.status}`);
    } else if (rem > 4_500) {
      await infer(carolKeyPlain, {
        model: "mockllm/std-plus",
        max_tokens: 1024,
        messages: [{ role: "user", content: "Medium fill step. [[mock:tokens=1024]]" }],
      });
    } else {
      const r = await infer(carolKeyPlain, {
        model: "mockllm/cheap-mini",
        max_tokens: 1024,
        messages: [{ role: "user", content: "Drain remaining micro quota cleanly. [[mock:tokens=1024]]" }],
      });
      if (r.status === 402) {
        carolRej = r;
        break;
      }
    }
  }
  assert.ok(carolRej && carolRej.status === 402, `expected Carol quota exhaustion 402, got ${carolRej ? carolRej.status : "none"}`);
  log(`Carol exhaustion probe status=${carolRej.status}`);

  // Carol requests: 1 rejected new_key + 1 pending $200 Tier-2 quota increase (Hank approved step 0, Dan pending step 1).
  const carolBadKeyReq = await api(tok.CAROL, "POST", "/approval-requests", {
    kind: "new_key",
    payload: { models: ["mockllm/strong-pro"], validity_days: 14, budget_policy: "reject", purpose: "Dedicated ablation key" },
    reason: "Separate key for overnight sweep",
  });
  await api(tok.HANK, "POST", `/approval-requests/${carolBadKeyReq.id}/reject`, {
    step: 0,
    reason: "Default key already includes strong-pro; no duplicate key needed",
  });

  const carolRaise = await api(tok.CAROL, "POST", "/approval-requests", {
    kind: "quota_increase",
    payload: { extra_micros_per_day: 50_000_000, days: 4 },
    reason: "Need full 210-item routing ablation sweep before paper deadline",
  });
  await api(tok.HANK, "POST", `/approval-requests/${carolRaise.id}/approve`, { step: 0, comment: "Approved for deadline week" });

  // Hank Tier-3 skip-level raise ($600 total): Hank -> skips team_lead -> Dan approves -> awaits Grace.
  const hankRaise = await api(tok.HANK, "POST", "/approval-requests", {
    kind: "quota_increase",
    payload: { extra_micros_per_day: 100_000_000, days: 6 },
    reason: "Department-wide synthetic dataset generation sprint",
  });
  await api(tok.DAN, "POST", `/approval-requests/${hankRaise.id}/approve`, { step: 0, comment: "Approved at department level" });

  // Devin gets an approved extra key so Key Management shows both default and applied keys.
  const devinKeyReq = await api(tok.DEVIN, "POST", "/approval-requests", {
    kind: "new_key",
    payload: { models: ["mockllm/cheap-mini", "mockllm/std-plus"], validity_days: 30, budget_policy: "downgrade", purpose: "CI smoke suite" },
    reason: "Automated staging regression runner",
  });
  await api(tok.ERIN, "POST", `/approval-requests/${devinKeyReq.id}/approve`, { step: 0, comment: "Approved for CI" });

  // Developer fault-injection traces for Devin & Olivia.
  const erinKeys = await api(tok.ERIN, "GET", "/me/keys");
  const erinDefault = erinKeys.items.find((k) => k.kind === "default");
  const devinKeys = await api(tok.DEVIN, "GET", "/me/keys");
  const devinApplied = devinKeys.items.find((k) => k.kind === "applied" && k.effective_status === "active") || devinKeys.items[0];
  const devinPlain = (await api(tok.DEVIN, "POST", `/grants/${devinApplied.id}/reveal`)).key;

  // Trigger model_not_permitted (if applied key excludes strong-pro), primary fallback, Jev timeout, all-upstream 500, normal.
  await infer(devinPlain, { model: "mockllm/strong-pro", messages: [{ role: "user", content: "Check permission scope." }] });
  const fallbackRes = await infer(aliceKeyPlain, {
    model: "auto",
    messages: [{ role: "user", content: "Write a Go unit test in ```func TestFoo``` style [[mock:status=500@std-plus]]" }],
  });
  const jevTimeoutRes = await infer(aliceKeyPlain, {
    model: "auto",
    messages: [{ role: "user", content: "Debug ```SELECT * FROM reservations;``` lock contention" }],
  }, { "x-jev-mock-fault": "timeout" });
  await infer(aliceKeyPlain, {
    model: "mockllm/cheap-mini",
    messages: [{ role: "user", content: "Fail both attempts [[mock:status=500]]" }],
  });

  // Olivia revokes Erin's default key (auto-reissues) and suspends Bob (sabbatical).
  await api(tok.OLIVIA, "POST", `/grants/${erinDefault.id}/revoke`, { reason: "Rotated after CI log exposure drill" });
  await api(tok.OLIVIA, "POST", "/admin/principals/bob/suspend", { reason: "On sabbatical — keys paused" });

  // Support assistant threads (in English!) + escalation handoff.
  const bobAsk = await api(tok.BOB, "POST", "/support/ask", { question: "How much quota do I have left today?" });
  await api(tok.BOB, "POST", "/support/ask", { thread_id: bobAsk.thread_id, question: "My request was rejected earlier; why?" });

  const aliceEscThread = await api(tok.ALICE, "POST", "/support/ask", { question: "Can we configure a custom webhook CIDR allowlist for team integrations?" });
  const aliceEsc = await api(tok.ALICE, "POST", `/support/threads/${aliceEscThread.thread_id}/escalate`, { note: "Need cloud egress CIDR review before launch" });
  await api(tok.OLIVIA, "POST", `/admin/support/escalations/${aliceEsc.id}/handoff`, {
    external_ref: "JIRA-AI-402",
    note: "Assigned to cloud network engineering queue",
  });

  const carolEscThread = await api(tok.CAROL, "POST", "/support/ask", { question: "Can I temporarily lift per-key concurrency for overnight evaluation?" });
  await api(tok.CAROL, "POST", `/support/threads/${carolEscThread.thread_id}/escalate`, { note: "Temporary burst concurrency needed this week" });

  // Alice BYOK connections (3 connections mirroring docs/img/byok-connections.png).
  const unpricedConn = await api(tok.ALICE, "POST", "/me/connections", {
    name: "Self-Hosted Qwen-72B (Unpriced)",
    kind: "self_hosted",
    protocol: "openai_chat_completions",
    base_url: `http://127.0.0.1:${MOCK_PORT}/v1`,
    api_key: "sk-self-unpriced-0001",
    models: ["std-plus"],
    model_tiers: { "std-plus": "std" },
    supports: { stream: true, tools: true, vision: false, json: true },
    context_window: 32768,
    max_output_tokens: 4096,
    pricing_known: false,
    allow_auto: true,
  });
  await api(tok.ALICE, "POST", "/me/connections", {
    name: "Lightweight vLLM Mini (Priced)",
    kind: "self_hosted",
    protocol: "openai_chat_completions",
    base_url: `http://127.0.0.1:${MOCK_PORT}/v1`,
    api_key: "sk-self-priced-0002",
    models: ["cheap-mini"],
    model_tiers: { "cheap-mini": "cheap" },
    supports: { stream: true, tools: false, vision: false, json: true },
    context_window: 16000,
    max_output_tokens: 4096,
    pricing_known: true,
    input_micro_usd_per_mtok: 100000,
    output_micro_usd_per_mtok: 400000,
    allow_auto: true,
  });
  await api(tok.ALICE, "POST", "/me/connections", {
    name: "Anthropic Official Key",
    kind: "anthropic",
    protocol: "anthropic_messages",
    api_key: "sk-ant-api03-placeholder-0003",
    models: ["claude-sonnet-4-6", "claude-opus-4-6"],
    model_tiers: { "claude-sonnet-4-6": "std", "claude-opus-4-6": "strong" },
    pricing_known: true,
    input_micro_usd_per_mtok: 3000000,
    output_micro_usd_per_mtok: 15000000,
    allow_auto: false,
  });

  // Trigger 1 priced BYOK request so BYOK usage summary shows both requests and unpriced count.
  await delay(100);
  const unpricedConnId = (unpricedConn && unpricedConn.connection ? unpricedConn.connection.id : unpricedConn.id);
  assert.ok(unpricedConnId, "missing unpricedConnId from POST /me/connections");
  return {
    fallbackReqId: fallbackRes.requestId,
    jevTimeoutReqId: jevTimeoutRes.requestId,
    aliceNormalReqId: fallbackRes.requestId,
    unpricedConnId,
  };
}

async function main() {
  assert.ok(fs.existsSync(CHROME_BIN), `Google Chrome missing at ${CHROME_BIN}`);
  fs.mkdirSync(OUT_DIR, { recursive: true });
  fs.rmSync(RUN_DIR, { recursive: true, force: true });
  fs.mkdirSync(path.join(RUN_DIR, "bifrost"), { recursive: true });

  const cfgPath = path.join(RUN_DIR, "jev.yaml");
  fs.copyFileSync(path.join(REPO_ROOT, "config/jev.en.example.yaml"), cfgPath);
  const secretsPath = path.join(RUN_DIR, "secrets.env");
  run(path.join(REPO_ROOT, "scripts/dev/ensure-secrets.sh"), [secretsPath, path.join(REPO_ROOT, "bin/jevctl"), cfgPath], {
    JEV_INCLUDE_BYOK_MASTER_KEY: "1",
  });
  const secrets = parseSecrets(secretsPath);

  const evalReportPath = path.join(RUN_DIR, "eval-report.json");
  fs.writeFileSync(evalReportPath, JSON.stringify({
    disclaimer: "Deterministic mock-provider evaluation: proves routing & ledger invariants only, not answer quality.",
    generated_at: new Date().toISOString(),
    dataset_size: 28,
    strategies: [
      { strategy: "fixed_cheap", total: 28, admitted: 28, rejected: 0, errors: 0, violations: 0, inconsistencies: 0, cost_micros: 1189 },
      { strategy: "fixed_strong", total: 28, admitted: 28, rejected: 0, errors: 0, violations: 0, inconsistencies: 0, cost_micros: 52549 },
      { strategy: "static", total: 28, admitted: 28, rejected: 0, errors: 0, violations: 0, inconsistencies: 0, cost_micros: 36070 },
      { strategy: "jev", total: 28, admitted: 28, rejected: 0, errors: 0, violations: 0, inconsistencies: 0, cost_micros: 5600 },
    ],
    invalid: [],
  }));

  const envProc = {
    ...process.env,
    ...secrets,
    JEV_DEV_MODE: "1",
  };
  delete envProc.ANTHROPIC_API_KEY;
  delete envProc.OPENAI_API_KEY;
  delete envProc.JEV_TYPESAFE_API_KEY;

  const mockProc = spawn(path.join(REPO_ROOT, "bin/mockllm"), ["-addr", `127.0.0.1:${MOCK_PORT}`], {
    cwd: REPO_ROOT,
    stdio: "ignore",
  });
  const gwProc = spawn(path.join(REPO_ROOT, "bin/jevgw"), [
    "-app-dir", path.join(RUN_DIR, "bifrost"),
    "-config", cfgPath,
    "-models", path.join(REPO_ROOT, "config/models.yaml"),
    "-db", path.join(RUN_DIR, "jev.db"),
    "-host", "127.0.0.1",
    "-port", String(GW_PORT),
    "-eval-report", evalReportPath,
  ], {
    cwd: REPO_ROOT,
    env: envProc,
    stdio: ["ignore", fs.openSync(path.join(RUN_DIR, "jevgw.log"), "w"), fs.openSync(path.join(RUN_DIR, "jevgw.err"), "w")],
  });

  const chromeUserDir = path.join(RUN_DIR, "chrome-profile");
  fs.mkdirSync(chromeUserDir, { recursive: true });
  let chromeProc = null;
  let cdp = null;

  const shutdown = async () => {
    if (cdp) cdp.close();
    for (const p of [chromeProc, gwProc, mockProc]) {
      if (p && !p.killed) {
        try { p.kill("SIGTERM"); } catch {}
      }
    }
    await delay(500);
    for (const p of [chromeProc, gwProc, mockProc]) {
      if (p && !p.killed) {
        try { p.kill("SIGKILL"); } catch {}
      }
    }
    fs.rmSync(RUN_DIR, { recursive: true, force: true });
  };

  try {
    await waitHTTP(`http://127.0.0.1:${MOCK_PORT}/healthz`, 200, 15000);
    await waitHTTP(`${GW_BASE}/jev/readyz`, 200, 30000);

    const tok = {
      ALICE: secrets.JEV_TOKEN_ALICE,
      BOB: secrets.JEV_TOKEN_BOB,
      CAROL: secrets.JEV_TOKEN_CAROL,
      DAN: secrets.JEV_TOKEN_DAN,
      DEVIN: secrets.JEV_TOKEN_DEVIN,
      ERIN: secrets.JEV_TOKEN_ERIN,
      FRANK: secrets.JEV_TOKEN_FRANK,
      GRACE: secrets.JEV_TOKEN_GRACE,
      HANK: secrets.JEV_TOKEN_HANK,
      OLIVIA: secrets.JEV_TOKEN_OLIVIA,
    };
    const meta = await seedDemoData(tok);

    // Find a normal trace for Alice so console-request-employee matches her personal view cleanly.
    const aliceTraces = await api(tok.ALICE, "GET", "/requests?mine=1");
    const aliceNormal = aliceTraces.items.find((t) => t.decision === "admitted" && t.settlement_state === "settled") || aliceTraces.items[0];
    assert.ok(aliceNormal, "alice trace missing");

    log("Launching headless Google Chrome CDP...");
    const cdpPortFile = path.join(chromeUserDir, "DevToolsActivePort");
    chromeProc = spawn(CHROME_BIN, [
      "--headless=new",
      "--disable-gpu",
      "--no-first-run",
      "--no-default-browser-check",
      "--remote-debugging-port=0",
      `--user-data-dir=${chromeUserDir}`,
      "about:blank",
    ], { stdio: "ignore" });

    const cdpDeadline = Date.now() + 15000;
    while (!fs.existsSync(cdpPortFile) && Date.now() < cdpDeadline) await delay(100);
    const [portLine] = fs.readFileSync(cdpPortFile, "utf8").trim().split(/\r?\n/);
    const targetsResp = await fetch(`http://127.0.0.1:${portLine}/json/list`);
    const targets = await targetsResp.json();
    const pageTarget = targets.find((t) => t.type === "page") || targets[0];
    assert.ok(pageTarget && pageTarget.webSocketDebuggerUrl, "Chrome page target not found");

    cdp = new CDPClient(pageTarget.webSocketDebuggerUrl);
    await cdp.connect();
    await cdp.send("Page.enable");
    await cdp.send("Runtime.enable");

    // Initialize origin once so sessionStorage can be written reliably before every role switch.
    await cdp.send("Page.navigate", { url: `${GW_BASE}/jev/?lang=en` });
    await delay(300);

    let navSeq = 0;
    const goto = async (token, hash, width = 1280, height = 800) => {
      navSeq++;
      await cdp.send("Emulation.setDeviceMetricsOverride", {
        width,
        height,
        deviceScaleFactor: 2,
        mobile: false,
      });
      await cdp.evalJS(`(() => {
        sessionStorage.setItem("jev.lang", "en");
        sessionStorage.setItem("jev.principalToken", ${JSON.stringify(token)});
      })()`);
      // Unique query string forces a full fresh document boot so app.js never retains prior persona state.
      await cdp.send("Page.navigate", { url: `${GW_BASE}/jev/?lang=en&v=${navSeq}${hash}` });
      // Wait for loading states & async data fetches to finish settling.
      const waitDeadline = Date.now() + 12000;
      while (Date.now() < waitDeadline) {
        const busy = await cdp.evalJS(`(() => {
          const loading = document.querySelectorAll('.state-loading').length;
          const mainText = (document.getElementById('main')?.innerText || '').trim();
          return loading > 0 || mainText.length < 15;
        })()`);
        if (!busy) break;
        await delay(120);
      }
      await delay(300);
      await cdp.evalJS(`if (document.activeElement && document.activeElement.blur) document.activeElement.blur();`);
    };

    const assertZeroHanAndSave = async (outFile, { fullPage = true, width = 1280, height = 800, clipHeight = null } = {}) => {
      const check = await cdp.evalJS(`(() => {
        const text = document.body.innerText || '';
        const m = text.match(/\\p{Script=Han}/gu);
        return { han: m ? m.slice(0, 10) : null, scrollH: Math.max(document.documentElement.scrollHeight, document.body.scrollHeight) };
      })()`);
      if (check.han) {
        throw new Error(`Han characters found on page for ${outFile}: ${JSON.stringify(check.han)}`);
      }
      const captureH = fullPage ? Math.min(Math.max(height, check.scrollH + 24), clipHeight || 3600) : height;
      const shot = await cdp.send("Page.captureScreenshot", {
        format: "png",
        clip: { x: 0, y: 0, width, height: captureH, scale: 1 },
        captureBeyondViewport: true,
      });
      fs.writeFileSync(path.join(OUT_DIR, outFile), Buffer.from(shot.data, "base64"));
      log(`Captured ${outFile} (${width}x${captureH} @2x)`);
    };

    // --- 4 Role Hero Screenshots (1100x688 @ 2x above-the-fold) ---
    await goto(tok.ALICE, "#/me", 1100, 688);
    await assertZeroHanAndSave("role-employee.png", { fullPage: false, width: 1100, height: 688 });

    await goto(tok.DAN, "#/approvals", 1100, 688);
    await assertZeroHanAndSave("role-manager.png", { fullPage: false, width: 1100, height: 688 });

    await goto(tok.OLIVIA, "#/admin/keys", 1100, 688);
    await assertZeroHanAndSave("role-ai-admin.png", { fullPage: false, width: 1100, height: 688 });

    await goto(tok.DEVIN, "#/dev", 1100, 688);
    await assertZeroHanAndSave("role-developer.png", { fullPage: false, width: 1100, height: 688 });

    // --- 3 v0.4 BYOK Interactive Views ---
    await goto(tok.ALICE, "#/me/connections", 1360, 820);
    await cdp.evalJS(`(() => {
      const h = document.getElementById('connections-list-h');
      if (h) h.scrollIntoView({ behavior: 'instant', block: 'start' });
    })()`);
    await delay(150);
    {
      const han = await cdp.evalJS(`(() => (document.body.innerText.match(/\\p{Script=Han}/gu) || null))()`);
      assert.equal(han, null, `Han chars on byok-connections: ${JSON.stringify(han)}`);
      const shot = await cdp.send("Page.captureScreenshot", { format: "png" });
      fs.writeFileSync(path.join(OUT_DIR, "byok-connections.png"), Buffer.from(shot.data, "base64"));
      log("Captured byok-connections.png (1360x820 scrolled table view @2x)");
    }

    // Playground: wait for /me/connections options to load, explicitly select unpriced BYOK model, stream, and capture!
    await goto(tok.ALICE, "#/me/playground", 1160, 800);
    const targetOpt = `${meta.unpricedConnId}/std-plus`;
    const optWait = Date.now() + 8000;
    while (Date.now() < optWait) {
      const ready = await cdp.evalJS(`(() => {
        const sel = document.querySelector('#main select');
        return sel ? Array.from(sel.options).some((o) => o.value === ${JSON.stringify(targetOpt)}) : false;
      })()`);
      if (ready) break;
      await delay(100);
    }
    const picked = await cdp.evalJS(`(() => {
      const sel = document.querySelector('#main select');
      sel.value = ${JSON.stringify(targetOpt)};
      const ta = document.querySelector('#main textarea');
      ta.value = "Explain in two sentences how BYOK tenant isolation prevents cross-user key leakage.";
      document.querySelector('#main button[type="submit"]').click();
      return sel.value;
    })()`);
    assert.equal(picked, targetOpt, "failed to select unpriced BYOK model");
    const pgDeadline = Date.now() + 12000;
    let byokReqId = "";
    while (Date.now() < pgDeadline) {
      byokReqId = await cdp.evalJS(`(() => {
        const a = document.querySelector('#main a[href^="#/requests/"]');
        const st = document.querySelector('#main [role="status"]')?.innerText || '';
        return (a && st.includes('completed')) ? a.textContent.trim() : '';
      })()`);
      if (byokReqId) break;
      await delay(150);
    }
    assert.ok(byokReqId, "Playground BYOK SSE trace link did not appear");
    await delay(200);
    await cdp.evalJS(`(() => {
      window.scrollTo(0, 220);
      if (document.activeElement && document.activeElement.blur) document.activeElement.blur();
    })()`);
    await delay(150);
    {
      const han = await cdp.evalJS(`(() => (document.body.innerText.match(/\\p{Script=Han}/gu) || null))()`);
      assert.equal(han, null, `Han chars on byok-playground: ${JSON.stringify(han)}`);
      const shot = await cdp.send("Page.captureScreenshot", { format: "png" });
      fs.writeFileSync(path.join(OUT_DIR, "byok-playground.png"), Buffer.from(shot.data, "base64"));
      log(`Captured byok-playground.png (req=${byokReqId})`);
    }

    await goto(tok.ALICE, `#/requests/${byokReqId}`, 1120, 820);
    await assertZeroHanAndSave("byok-trace-detail.png", { fullPage: true, width: 1120, height: 820 });

    // --- 19 Full Console Walkthrough Screenshots ---
    await goto(tok.ALICE, "#/me", 1280, 900);
    await assertZeroHanAndSave("console-my-ai.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.CAROL, "#/me", 1280, 900);
    await assertZeroHanAndSave("console-my-ai-exhausted.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.CAROL, "#/me/requests", 1280, 900);
    await assertZeroHanAndSave("console-my-requests.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.ALICE, "#/me/calls", 1280, 900);
    await assertZeroHanAndSave("console-my-calls.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.ALICE, `#/requests/${aliceNormal.jev_request_id}`, 1280, 900);
    await assertZeroHanAndSave("console-request-employee.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.BOB, "#/assistant", 1280, 900);
    await assertZeroHanAndSave("console-assistant.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DAN, "#/approvals", 1280, 900);
    await assertZeroHanAndSave("console-approvals.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.GRACE, "#/approvals", 1280, 900);
    await assertZeroHanAndSave("console-approvals-executive.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DAN, "#/team-usage", 1280, 900);
    await assertZeroHanAndSave("console-team-usage.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.OLIVIA, "#/admin/keys", 1280, 900);
    await assertZeroHanAndSave("console-key-admin.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.OLIVIA, "#/admin/anomalies", 1280, 900);
    await assertZeroHanAndSave("console-anomalies.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.OLIVIA, "#/admin/support", 1280, 900);
    await assertZeroHanAndSave("console-support-admin.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.OLIVIA, "#/reconciliation", 1280, 900);
    await assertZeroHanAndSave("console-reconciliation.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.OLIVIA, "#/audit", 1280, 900);
    await assertZeroHanAndSave("console-audit.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DEVIN, "#/dev", 1280, 900);
    await assertZeroHanAndSave("console-dev-overview.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DEVIN, "#/requests", 1280, 900);
    await assertZeroHanAndSave("console-requests.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DEVIN, `#/requests/${meta.fallbackReqId}`, 1280, 900);
    await assertZeroHanAndSave("console-request-detail.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.DEVIN, `#/requests/${meta.jevTimeoutReqId}`, 1280, 900);
    await assertZeroHanAndSave("console-request-jev-timeout.png", { fullPage: true, width: 1280, height: 900 });

    await goto(tok.FRANK, "#/costs", 1280, 900);
    await assertZeroHanAndSave("console-costs.png", { fullPage: true, width: 1280, height: 900 });

    log("All 26 English screenshots captured and verified zero Han characters!");
  } finally {
    await shutdown();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
