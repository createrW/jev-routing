// Console i18n helper (zh-CN default, en switchable). Stored in sessionStorage only.
const LANG_KEY = "jev.lang";
let memLang = "zh-CN";

export function normalizeLang(raw) {
  const s = String(raw || "").trim().toLowerCase();
  return s === "en" || s.startsWith("en-") || s.startsWith("en_") ? "en" : "zh-CN";
}

export function getLang() {
  try {
    if (typeof sessionStorage !== "undefined" && sessionStorage && typeof sessionStorage.getItem === "function") {
      const v = sessionStorage.getItem(LANG_KEY);
      if (v) {
        memLang = normalizeLang(v);
        return memLang;
      }
    }
  } catch {
    // Ignore restricted sessionStorage contexts in Node unit tests.
  }
  return memLang;
}

export function setLang(lang) {
  const next = normalizeLang(lang);
  memLang = next;
  try {
    if (typeof sessionStorage !== "undefined" && sessionStorage && typeof sessionStorage.setItem === "function") {
      sessionStorage.setItem(LANG_KEY, next);
    }
  } catch {
    // Ignore restricted sessionStorage contexts in Node unit tests.
  }
  return next;
}

export function isEn() {
  return getLang() === "en";
}

export function t(zh, en) {
  return isEn() ? en : zh;
}

export function joinList(items) {
  return (items || []).join(isEn() ? ", " : "、");
}

export function syncLangFromLocation(loc) {
  if (!loc) return getLang();
  try {
    const search = String(loc.search || "");
    if (search) {
      const sp = new URLSearchParams(search);
      if (sp.has("lang")) return setLang(sp.get("lang"));
    }
    const hash = String(loc.hash || "");
    const qIdx = hash.indexOf("?");
    if (qIdx >= 0) {
      const hp = new URLSearchParams(hash.slice(qIdx + 1));
      if (hp.has("lang")) return setLang(hp.get("lang"));
    }
  } catch {
    // Ignore malformed query params.
  }
  return getLang();
}
