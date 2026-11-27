// 控制面 API 封装：鉴权、错误归一化与 Idempotency-Key。token 只放在 sessionStorage（KTD14）。

const TOKEN_KEY = "jev.principalToken";
const BASE = "/jev/api/v1";

export class ApiError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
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

// api 发送请求。写操作默认附带新的 Idempotency-Key（每次提交一个）；领取 Key 时传 { idempotent: false }。
export async function api(method, path, body, options = {}) {
  const headers = { Authorization: "Bearer " + getToken(), Accept: "application/json" };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (method !== "GET" && options.idempotent !== false) headers["Idempotency-Key"] = crypto.randomUUID();
  let resp;
  try {
    resp = await fetch(BASE + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: "same-origin",
      cache: "no-store",
      referrerPolicy: "no-referrer",
    });
  } catch {
    throw new ApiError(0, "network_error", "网络错误，请检查网关是否在运行后重试。");
  }
  let data = null;
  try {
    data = await resp.json();
  } catch {
    data = null;
  }
  if (resp.status === 401) {
    clearToken();
    window.dispatchEvent(new CustomEvent("jev:unauthorized"));
  }
  if (!resp.ok) {
    const err = data && data.error ? data.error : {};
    throw new ApiError(resp.status, err.code || "http_" + resp.status, err.message || resp.statusText || "请求失败");
  }
  return data;
}
