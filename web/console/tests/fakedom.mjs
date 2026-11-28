// 测试用的最小 DOM：只支持 dom.js 用到的接口，用于断言渲染只产生元素与文本节点。
class Node {
  constructor(nodeType) {
    this.nodeType = nodeType;
    this.childNodes = [];
    this.parentNode = null;
  }
  get firstChild() {
    return this.childNodes[0] || null;
  }
  appendChild(child) {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  removeChild(child) {
    this.childNodes = this.childNodes.filter((c) => c !== child);
    child.parentNode = null;
    return child;
  }
  get textContent() {
    return this.nodeType === 3 ? this.data : this.childNodes.map((c) => c.textContent).join("");
  }
}

class Element extends Node {
  constructor(tag) {
    super(1);
    this.tagName = tag.toUpperCase();
    this.attributes = {};
    this.listeners = {};
    this.className = "";
  }
  setAttribute(k, v) {
    this.attributes[k] = String(v);
  }
  getAttribute(k) {
    return this.attributes[k] ?? null;
  }
  addEventListener(ev, fn) {
    (this.listeners[ev] = this.listeners[ev] || []).push(fn);
  }
}

class Text extends Node {
  constructor(data) {
    super(3);
    this.data = data;
  }
}

export function installFakeDocument() {
  globalThis.document = {
    createElement: (tag) => new Element(tag),
    createTextNode: (data) => new Text(data),
    getElementById: () => null,
  };
  return globalThis.document;
}

export function walk(node, fn) {
  fn(node);
  for (const c of node.childNodes || []) walk(c, fn);
}

// installRichDocument 在最小 DOM 上补充视图渲染用到的接口：可写的 textContent、focus / select / remove / contains、
// 对话框（showModal；close 同步派发 close 事件）、document.body 与 activeElement。
export function installRichDocument() {
  const doc = installFakeDocument();
  const base = doc.createElement;
  doc.activeElement = null;
  doc.createElement = (tag) => {
    const e = base(tag);
    Object.defineProperty(e, "textContent", {
      configurable: true,
      get() {
        return e.childNodes.map((c) => c.textContent).join("");
      },
      set(v) {
        for (const c of e.childNodes) c.parentNode = null;
        e.childNodes = [];
        if (v !== null && v !== undefined && v !== "") e.appendChild(doc.createTextNode(String(v)));
      },
    });
    e.focus = () => {
      doc.activeElement = e;
    };
    e.select = () => {};
    e.contains = (n) => {
      let hit = false;
      walk(e, (x) => {
        if (x === n) hit = true;
      });
      return hit;
    };
    e.remove = () => {
      if (e.parentNode) e.parentNode.removeChild(e);
    };
    e.dispatch = (type, ev = {}) => {
      for (const f of e.listeners[type] || []) f(ev);
      return ev;
    };
    // DOM 的 append：节点原样追加，字符串变成文本节点。
    e.append = (...nodes) => {
      for (const n of nodes) e.appendChild(typeof n === "object" && n !== null && "nodeType" in n ? n : doc.createTextNode(String(n)));
    };
    // 表单控件的 value 默认是空字符串；select 未显式赋值时取选中的 option（没有选中的取第一个）。
    if (tag === "input" || tag === "textarea") e.value = "";
    if (tag === "select") {
      let explicit;
      Object.defineProperty(e, "value", {
        configurable: true,
        get() {
          if (explicit !== undefined) return explicit;
          const opts = [];
          walk(e, (n) => {
            if (n.nodeType === 1 && n.tagName === "OPTION") opts.push(n);
          });
          const chosen = opts.find((o) => o.selected) || opts[0];
          return chosen ? String(chosen.value ?? chosen.textContent) : "";
        },
        set(v) {
          explicit = String(v);
        },
      });
    }
    if (tag === "dialog") {
      e.open = false;
      e.showModal = () => {
        e.open = true;
      };
      e.close = () => {
        if (!e.open) return;
        e.open = false;
        e.dispatch("close");
      };
    }
    return e;
  };
  doc.body = doc.createElement("body");
  doc.contains = (n) => doc.body.contains(n);
  return doc;
}

export function find(root, pred) {
  let hit = null;
  walk(root, (n) => {
    if (!hit && n.nodeType === 1 && pred(n)) hit = n;
  });
  return hit;
}

export function findAll(root, pred) {
  const out = [];
  walk(root, (n) => {
    if (n.nodeType === 1 && pred(n)) out.push(n);
  });
  return out;
}

// button 按文字找按钮。
export function button(root, text) {
  return find(root, (n) => n.tagName === "BUTTON" && n.textContent.includes(text));
}

// click 依次调用按钮的 click 监听器并等待它们返回的 Promise。
export async function click(el) {
  await Promise.all((el.listeners.click || []).map((f) => f({ preventDefault() {} })));
}

export const flush = () => new Promise((r) => setTimeout(r, 0));
