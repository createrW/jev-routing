// 控制面 API 封装：鉴权、错误归一化与 Idempotency-Key。token 只放在 sessionStorage（KTD14）。
import { isEn, t } from "./i18n.js";

const TOKEN_KEY = "jev.principalToken";
const BASE = "/jev/api/v1";

// TIMEOUT_MS 是单个请求的超时：网关卡住时界面给出明确的错误，而不是一直“加载中”（计划 003 的 KTD15）。
export const TIMEOUT_MS = 15000;

// submitIntent 返回一个函数：同一个对话框里内容不变的重试拿到同一个 Idempotency-Key，内容改了就换新键（评审 #10）。
// 超时或网络错误时服务端可能已经创建了申请；用户再点提交时复用原来的键，服务端会重放第一次的结果，不会产生第二条申请。
// 内容变化时必须换键，否则服务端会把“同一个键、不同内容”当成冲突。
export function submitIntent() {
  let lastBody = null;
  let key = null;
  return (body) => {
    const text = JSON.stringify(body);
    if (text !== lastBody) {
      lastBody = text;
      key = crypto.randomUUID();
    }
    return key;
  };
}

export class ApiError extends Error {
  constructor(status, code, message, retryAfter) {
    super(message);
    this.status = status;
    this.code = code;
    // retryAfter 是 429 / 503 响应里 Retry-After 给出的秒数（没有时为 0）。
    this.retryAfter = retryAfter || 0;
  }
}

export function getToken() {
  return sessionStorage.getItem(TOKEN_KEY) || "";
}

export function setToken(token) {
  sessionStorage.setItem(TOKEN_KEY, token);
}

export function clearToken() {
  sessionStorage.removeItem(TOKEN_KEY);
}

// api 发送请求。写操作默认附带新的 Idempotency-Key（每次调用一个）；同一次提交意图的重试传 { idempotencyKey } 复用
// （见 submitIntent）；查看 Key 时传 { idempotent: false }。
export async function api(method, path, body, options = {}) {
  const headers = { Authorization: "Bearer " + getToken(), Accept: "application/json" };
  if (isEn()) headers["Accept-Language"] = "en";
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET" && options.idempotent !== false) headers["Idempotency-Key"] = options.idempotencyKey || crypto.randomUUID();
  const controller = typeof AbortController === "function" ? new AbortController() : null;
  const timer = controller ? setTimeout(() => controller.abort(), options.timeoutMs || TIMEOUT_MS) : null;
  let resp;
  let data = null;
  // 超时覆盖整个请求（含读取响应体）：响应头到了但响应体卡住时同样按超时处理。
  try {
    resp = await fetch(BASE + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: "same-origin",
      cache: "no-store",
      referrerPolicy: "no-referrer",
      signal: controller ? controller.signal : undefined,
    });
    try {
      data = await resp.json();
    } catch (e) {
      if (e && e.name === "AbortError") throw e;
      data = null; // 非 JSON 响应体（例如代理返回的错误页）
    }
  } catch (e) {
    if (e && e.name === "AbortError") throw new ApiError(0, "timeout", t("请求超时，请稍后重试。", "Request timed out; please retry shortly."));
    throw new ApiError(0, "network_error", t("网络错误，请检查网关是否在运行后重试。", "Network error; verify the gateway is running and retry."));
  } finally {
    if (timer) clearTimeout(timer);
  }
  if (resp.status === 401) {
    clearToken();
    window.dispatchEvent(new CustomEvent("jev:unauthorized"));
  }
  if (!resp.ok) {
    const err = data && data.error ? data.error : {};
    const retry = resp.headers && typeof resp.headers.get === "function" ? Number(resp.headers.get("Retry-After")) || 0 : 0;
    throw new ApiError(resp.status, err.code || "http_" + resp.status, err.message || resp.statusText || t("请求失败", "Request failed"), retry);
  }
  return data;
}
