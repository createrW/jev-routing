// 安全的 DOM 构造（KTD14）：只创建元素与文本节点，从不解析 HTML 字符串。
// 所有来自 API 的字符串都作为文本节点插入；事件处理只能通过 props.on 注册，禁止 on* 属性。

// 只允许站内路径、hash 路由与 http(s) 地址；“//evil.example”与“/\\evil.example”会被浏览器当成其他站点，一律拒绝（计划 003 的 KTD15）。
export const SAFE_URL = /^(\/(?![\/\\])|#|https?:\/\/)/i;

export function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [key, value] of Object.entries(props || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === "on") {
      for (const [event, fn] of Object.entries(value)) el.addEventListener(event, fn);
      continue;
    }
    if (/^on/i.test(key)) throw new Error("event handler attributes are not allowed; use props.on");
    if ((key === "href" || key === "src" || key === "action") && !SAFE_URL.test(String(value))) {
      throw new Error("unsafe URL in " + key);
    }
    if (key === "class") el.className = String(value);
    else if (key === "value") el.value = String(value);
    else if (key === "checked" || key === "disabled" || key === "selected" || key === "required" || key === "readOnly") el[key] = Boolean(value);
    else el.setAttribute(key, value === true ? "" : String(value));
  }
  append(el, children);
  return el;
}

export function append(el, children) {
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    el.appendChild(typeof child === "object" && "nodeType" in child ? child : document.createTextNode(String(child)));
  }
  return el;
}

export function clear(el) {
  while (el.firstChild) el.removeChild(el.firstChild);
  return el;
}

export function replace(el, ...children) {
  clear(el);
  return append(el, children);
}
