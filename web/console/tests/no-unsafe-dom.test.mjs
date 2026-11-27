import test from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");

function files(dir) {
  return readdirSync(dir).flatMap((name) => {
    const p = join(dir, name);
    if (name === "tests" || name === "node_modules") return [];
    return statSync(p).isDirectory() ? files(p) : /\.(js|html|css)$/.test(name) ? [p] : [];
  });
}

const FORBIDDEN = [/innerHTML/, /outerHTML/, /insertAdjacentHTML/, /document\.write/, /\beval\(/, /new Function\(/, /localStorage/, /setAttribute\(\s*["']on/i];

test("console sources never use unsafe DOM sinks or localStorage", () => {
  const all = files(root);
  assert.ok(all.length >= 14, "expected the console sources to be scanned");
  for (const f of all) {
    const src = readFileSync(f, "utf8");
    for (const re of FORBIDDEN) assert.ok(!re.test(src), `${f} matches ${re}`);
  }
});

test("index.html has no inline scripts or styles", () => {
  const html = readFileSync(join(root, "index.html"), "utf8");
  assert.ok(!/<script(?![^>]*\bsrc=)[^>]*>/i.test(html), "inline <script> without src");
  assert.ok(!/\sstyle=/i.test(html), "inline style attribute");
  assert.ok(!/\son[a-z]+=/i.test(html), "inline event handler");
});
