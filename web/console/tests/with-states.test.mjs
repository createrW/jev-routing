import test from "node:test";
import assert from "node:assert/strict";
import { installFakeDocument, walk } from "./fakedom.mjs";
import { h } from "../dom.js";
import { withStates } from "../views/common.js";

// 在最小 DOM 上补充 withStates 用到的 activeElement / contains / focus。
function setup() {
  const doc = installFakeDocument();
  const create = doc.createElement;
  doc.activeElement = null;
  doc.createElement = (tag) => {
    const el = create(tag);
    el.contains = (n) => {
      let found = false;
      walk(el, (x) => { if (x === n) found = true; });
      return found;
    };
    el.focus = () => { doc.activeElement = el; };
    return el;
  };
  const body = doc.createElement("body");
  doc.contains = (n) => body.contains(n);
  const container = doc.createElement("div");
  body.appendChild(container);
  return { doc, container };
}

const deferred = () => {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
};

test("an older response arriving late does not overwrite the latest result", async () => {
  const { container } = setup();
  const slow = deferred();
  const fast = deferred();
  const first = withStates(container, () => slow.promise);
  const second = withStates(container, () => fast.promise);
  fast.resolve(h("p", null, "new"));
  await second;
  slow.resolve(h("p", null, "old"));
  await first;
  assert.equal(container.textContent, "new");
});

test("a stale failure does not replace the latest result with an error", async () => {
  const { container } = setup();
  const slow = deferred();
  const first = withStates(container, () => slow.promise);
  await withStates(container, async () => h("p", null, "new"));
  slow.reject(new Error("boom"));
  await first;
  assert.equal(container.textContent, "new");
});

test("focus moves to the container when the focused button is rebuilt", async () => {
  const { doc, container } = setup();
  await withStates(container, async () => h("button", { type: "button" }, "批准"));
  const button = container.firstChild;
  doc.activeElement = button;
  await withStates(container, async () => h("p", null, "reloaded"));
  assert.equal(doc.activeElement, container);
  assert.equal(container.getAttribute("tabindex"), "-1");
  assert.equal(container.textContent, "reloaded");
});

test("focus outside the container is left alone", async () => {
  const { doc, container } = setup();
  const other = doc.createElement("button");
  doc.activeElement = other;
  await withStates(container, async () => h("p", null, "x"));
  assert.equal(doc.activeElement, other);
});
