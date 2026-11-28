// API 封装：超时（含响应体）、Retry-After、写操作的 Idempotency-Key 与查看 Key 的例外。
import test from "node:test";
import assert from "node:assert/strict";
import { api, ApiError, TIMEOUT_MS } from "../api.js";

globalThis.sessionStorage = { getItem: () => "tok", setItem() {}, removeItem() {} };
globalThis.window = { dispatchEvent() {} };

test("the default timeout is 15 seconds", () => {
  assert.equal(TIMEOUT_MS, 15000);
});

test("a stalled request fails with a timeout error", async () => {
  globalThis.fetch = (_url, init) => new Promise((_res, rej) => {
    init.signal.addEventListener("abort", () => rej(Object.assign(new Error("aborted"), { name: "AbortError" })));
  });
  await assert.rejects(api("GET", "/me", undefined, { timeoutMs: 20 }), (e) => e instanceof ApiError && e.status === 0 && e.code === "timeout" && /超时/.test(e.message));
});

test("a stalled response body also times out", async () => {
  globalThis.fetch = async (_url, init) => ({
    status: 200, ok: true,
    json: () => new Promise((_res, rej) => init.signal.addEventListener("abort", () => rej(Object.assign(new Error("aborted"), { name: "AbortError" })))),
  });
  await assert.rejects(api("GET", "/me", undefined, { timeoutMs: 20 }), (e) => e.code === "timeout");
});

test("429 carries Retry-After seconds", async () => {
  globalThis.fetch = async () => ({
    status: 429, ok: false, statusText: "Too Many Requests",
    headers: { get: (k) => (k === "Retry-After" ? "7" : null) },
    json: async () => ({ error: { code: "rate_limited", message: "too many key reveals; retry in 7 seconds" } }),
  });
  await assert.rejects(api("POST", "/grants/g1/reveal", undefined, { idempotent: false }), (e) => e.status === 429 && e.code === "rate_limited" && e.retryAfter === 7);
});

test("non-JSON error bodies still produce an ApiError", async () => {
  globalThis.fetch = async () => ({ status: 502, ok: false, statusText: "Bad Gateway", json: async () => { throw new SyntaxError("x"); } });
  await assert.rejects(api("GET", "/me"), (e) => e.status === 502 && e.code === "http_502" && e.retryAfter === 0);
});

test("writes carry an Idempotency-Key except key reveals", async () => {
  const seen = [];
  globalThis.fetch = async (url, init) => {
    seen.push([url, init.headers["Idempotency-Key"]]);
    return { status: 200, ok: true, json: async () => ({}) };
  };
  await api("POST", "/approval-requests", { kind: "new_key" });
  await api("POST", "/grants/g1/reveal", undefined, { idempotent: false });
  await api("GET", "/me");
  await api("POST", "/approval-requests", { kind: "new_key" }, { idempotencyKey: "k-fixed" });
  assert.match(seen[0][1], /^[0-9a-f-]{36}$/);
  assert.equal(seen[1][1], undefined);
  assert.equal(seen[2][1], undefined);
  assert.equal(seen[3][1], "k-fixed", "a caller-supplied key is sent as is");
});
