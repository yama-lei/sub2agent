"use strict";
// Cloud workspaces page. Everything the server, an agent or GitHub sends is
// untrusted: it only ever reaches the DOM through textContent / text nodes.
(() => {

// ---------------------------------------------------------------- DOM helpers
const $ = (s) => document.querySelector(s);
function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "value") e.value = v;
    else if (k === "checked" || k === "open" || k === "selected") e[k] = true;
    else e.setAttribute(k, v === true ? "" : v);
  }
  add(e, ...kids);
  return e;
}
function add(e, ...kids) {
  for (const k of kids.flat(Infinity)) if (k != null && k !== false) e.append(k instanceof Node ? k : String(k));
  return e;
}
function fill(e, ...kids) { e.replaceChildren(); return add(e, ...kids); }
function option(value, label, selected) {
  const o = h("option", {}, label);
  o.value = value; o.selected = !!selected;
  return o;
}
// Only http(s) URLs ever become links.
function safeURL(u) {
  if (typeof u !== "string" || !/^https?:\/\//i.test(u.trim())) return null;
  try { return new URL(u.trim()).href; } catch (_) { return null; }
}
function extLink(url, label, cls) {
  const u = safeURL(url);
  if (!u) return h("span", {class: cls}, label);
  return h("a", {href: u, target: "_blank", rel: "noopener noreferrer", class: cls}, label);
}
const str = (v) => v == null ? "" : typeof v === "string" ? v : JSON.stringify(v, null, 2);
const stripAnsi = (s) => s.replace(/\x1b(\[[0-9;?]*[ -\/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?)/g, "");
function clip(s, n) { return s.length > n ? s.slice(0, n) + "\n… (" + (s.length - n) + " more characters not shown)" : s; }
// Accepts unix seconds, unix milliseconds or an RFC 3339 string.
function toDate(t) {
  if (!t) return null;
  const d = new Date(typeof t === "number" ? (t > 1e12 ? t : t * 1000) : t);
  return isNaN(d) || d.getFullYear() < 2000 ? null : d;
}
function when(t) {
  const d = toDate(t);
  if (!d) return "never";
  const s = (Date.now() - d) / 1000, a = Math.abs(s);
  if (a < 60) return s < 0 ? "in a moment" : "just now";
  const v = a < 3600 ? Math.floor(a / 60) + " min" : a < 86400 ? Math.floor(a / 3600) + " h" : Math.floor(a / 86400) + " d";
  return s < 0 ? "in " + v : v + " ago";
}
function toast(msg, bad) {
  const t = $("#toast"); t.textContent = msg; t.className = "toast" + (bad ? " bad" : ""); t.hidden = false;
  clearTimeout(toast.timer); toast.timer = setTimeout(() => { t.hidden = true; }, bad ? 6000 : 3000);
}
function store(k, v) {
  try {
    if (v === undefined) return localStorage.getItem("s2a.ws." + k);
    localStorage.setItem("s2a.ws." + k, v);
  } catch (_) {}
  return null;
}
const mobile = () => matchMedia("(max-width: 820px)").matches;

// ---------------------------------------------------------------- markdown
// A small renderer that builds DOM nodes; no HTML is ever parsed. Search
// distances and nesting are bounded so hostile text can't stall the page.
const SPAN = 4000, DEPTH = 8;
function markdown(src) {
  const root = h("div", {class: "md"});
  blocks(root, String(src).replace(/\r\n?/g, "\n").split("\n"), 0);
  return root;
}
const FENCE = /^(\s{0,8})(`{3,}|~{3,})\s*([^`]*)$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const TSEP = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;
const isHR = (l) => /^\s{0,3}([-*_])(\s*\1){2,}\s*$/.test(l);
function cells(line) {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|") && !s.endsWith("\\|")) s = s.slice(0, -1);
  return s.split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, "|"));
}
function blocks(out, lines, depth) {
  let i = 0;
  const startsBlock = (j) => {
    const l = lines[j];
    return FENCE.test(l) || /^#{1,6}\s/.test(l) || ITEM.test(l) || /^\s{0,3}>/.test(l) || isHR(l) ||
      (l.includes("|") && j + 1 < lines.length && lines[j + 1].includes("|") && TSEP.test(lines[j + 1]));
  };
  while (i < lines.length) {
    const line = lines[i];
    let m;
    if (!line.trim()) { i++; continue; }
    if ((m = FENCE.exec(line))) {
      const [, indent, fence, lang] = m, body = [];
      for (i++; i < lines.length; i++) {
        const t = lines[i].trim();
        if (t.startsWith(fence) && t === t[0].repeat(t.length)) { i++; break; }
        body.push(lines[i].startsWith(indent) ? lines[i].slice(indent.length) : lines[i]);
      }
      out.append(h("pre", {}, h("code", {"data-lang": lang.trim() || null}, body.join("\n"))));
      continue;
    }
    if ((m = /^(#{1,6})\s+(.*)$/.exec(line))) {
      out.append(inline(h("h" + m[1].length), m[2].replace(/\s+#+\s*$/, ""), 0));
      i++; continue;
    }
    if (isHR(line)) { out.append(h("hr")); i++; continue; }
    if (/^\s{0,3}>/.test(line)) {
      const body = [];
      while (i < lines.length && /^\s{0,3}>/.test(lines[i])) body.push(lines[i++].replace(/^\s{0,3}>\s?/, ""));
      const q = h("blockquote");
      if (depth < DEPTH) blocks(q, body, depth + 1); else q.append(body.join("\n"));
      out.append(q); continue;
    }
    if (line.includes("|") && i + 1 < lines.length && lines[i + 1].includes("|") && TSEP.test(lines[i + 1])) {
      const head = cells(line), tbody = h("tbody");
      const htr = h("tr", {}, head.map((c) => inline(h("th"), c, 0)));
      for (i += 2; i < lines.length && lines[i].includes("|") && lines[i].trim(); i++) {
        const row = cells(lines[i]);
        tbody.append(h("tr", {}, head.map((_, k) => inline(h("td"), row[k] || "", 0))));
      }
      out.append(h("div", {class: "tw"}, h("table", {}, h("thead", {}, htr), tbody)));
      continue;
    }
    if ((m = ITEM.exec(line))) {
      const base = m[1].length, ordered = /\d/.test(m[2]);
      const list = h(ordered ? "ol" : "ul");
      if (ordered && parseInt(m[2], 10) !== 1) list.setAttribute("start", String(parseInt(m[2], 10)));
      while (i < lines.length) {
        const it = ITEM.exec(lines[i]);
        if (!it || it[1].length !== base || /\d/.test(it[2]) !== ordered) break;
        const content = it[1].length + it[2].length + 1, body = [it[3]];
        for (i++; i < lines.length; i++) {
          const l = lines[i], ind = l.length - l.trimStart().length;
          if (!l.trim()) {
            // a blank line stays in the item only if indented text follows
            const n = lines[i + 1];
            if (n != null && n.trim() && n.length - n.trimStart().length > base) { body.push(""); continue; }
            break;
          }
          if (ind > base) body.push(l.slice(Math.min(ind, content)));
          else if (!startsBlock(i)) body.push(l);
          else break;
        }
        const li = h("li");
        const task = /^\[([ xX])\]\s+(.*)$/.exec(body[0]);
        if (task) {
          li.className = "task"; body[0] = task[2];
          li.append(task[1] === " " ? "☐ " : "☑ ");
        }
        let k = 1;
        while (k < body.length && body[k].trim() && !FENCE.test(body[k]) && !ITEM.test(body[k])) k++;
        inline(li, body.slice(0, k).join("\n"), 0);
        const rest = body.slice(k);
        if (rest.length) { if (depth < DEPTH) blocks(li, rest, depth + 1); else li.append(rest.join("\n")); }
        list.append(li);
        // blank lines between items of one list
        let j = i; while (j < lines.length && !lines[j].trim()) j++;
        const nx = j < lines.length && ITEM.exec(lines[j]);
        if (nx && nx[1].length === base && /\d/.test(nx[2]) === ordered) i = j;
      }
      out.append(list); continue;
    }
    const para = [line];
    for (i++; i < lines.length && lines[i].trim() && !startsBlock(i); i++) para.push(lines[i]);
    out.append(inline(h("p"), para.join("\n"), 0));
  }
}
function find(s, what, from) {
  const k = s.slice(from, from + SPAN).indexOf(what);
  return k < 0 ? -1 : from + k;
}
function inline(el, s, depth) {
  if (depth > DEPTH) { el.append(s); return el; }
  let text = "", i = 0;
  const flush = () => { if (text) { el.append(text); text = ""; } };
  const word = (c) => !!c && /[\p{L}\p{N}]/u.test(c);
  while (i < s.length) {
    const c = s[i];
    if (c === "\\" && i + 1 < s.length && /[!-\/:-@\[-`{-~]/.test(s[i + 1])) { text += s[i + 1]; i += 2; continue; }
    if (c === "`") {
      let n = 1; while (s[i + n] === "`") n++;
      const mark = "`".repeat(n), end = find(s, mark, i + n);
      if (end > 0) {
        flush();
        let code = s.slice(i + n, end);
        if (code.length > 2 && code.startsWith(" ") && code.endsWith(" ")) code = code.slice(1, -1);
        el.append(h("code", {}, code)); i = end + n; continue;
      }
      text += mark; i += n; continue;
    }
    if (c === "*" || c === "_" || c === "~") {
      const dbl = s[i + 1] === c, mark = dbl ? c + c : c;
      const ok = (c !== "~" || dbl) && (c !== "_" || !word(s[i - 1])) && s[i + mark.length] && !/\s/.test(s[i + mark.length]);
      if (ok) {
        let end = find(s, mark, i + mark.length + 1);
        const cantClose = (k) => /\s/.test(s[k - 1]) || (c === "_" && word(s[k + mark.length]));
        // a bounded number of candidates: unclosable marks must not go quadratic
        for (let tries = 0; end > 0 && cantClose(end); tries++) end = tries < 16 ? find(s, mark, end + 1) : -1;
        // "**a *b***": close the outer mark on the last characters of the run
        if (end > 0) while (dbl && s[end + 2] === c) end++;
        if (end > 0) {
          flush();
          el.append(inline(h(c === "~" ? "del" : dbl ? "strong" : "em"), s.slice(i + mark.length, end), depth + 1));
          i = end + mark.length; continue;
        }
      }
      text += mark; i += mark.length; continue;
    }
    if (c === "[" || (c === "!" && s[i + 1] === "[")) {
      const open = c === "!" ? i + 1 : i;
      let close = -1, level = 0;
      for (let k = open; k < Math.min(s.length, open + SPAN); k++) {
        if (s[k] === "[") level++;
        else if (s[k] === "]" && --level === 0) { close = k; break; }
      }
      if (close > 0 && s[close + 1] === "(") {
        let end = -1, par = 0;
        for (let k = close + 1; k < Math.min(s.length, close + SPAN); k++) {
          if (s[k] === "(") par++;
          else if (s[k] === ")" && --par === 0) { end = k; break; }
        }
        if (end > 0) {
          const url = safeURL(s.slice(close + 2, end).trim().split(/\s+/)[0].replace(/^<|>$/g, ""));
          const label = s.slice(open + 1, close) || url || "";
          flush();
          if (url) {
            const a = h("a", {href: url, target: "_blank", rel: "noopener noreferrer", title: url});
            el.append(inline(a, label, depth + 1));
          } else {
            inline(el, label, depth + 1);
          }
          i = end + 1; continue;
        }
      }
      text += c; i++; continue;
    }
    if (c === "h" && !word(s[i - 1])) {
      const m = /^https?:\/\/[^\s<>"'`]+/.exec(s.slice(i, i + 2000));
      if (m) {
        let raw = m[0];
        while (/[.,;:!?*_~\]]$/.test(raw) || (raw.endsWith(")") && !raw.includes("("))) raw = raw.slice(0, -1);
        if (safeURL(raw)) { flush(); el.append(extLink(raw, raw)); i += raw.length; continue; }
      }
    }
    if (c === "\n") {
      if (text.endsWith("  ")) { text = text.trimEnd(); flush(); el.append(h("br")); }
      else text += "\n";
      i++; continue;
    }
    text += c; i++;
  }
  flush();
  return el;
}

// ---------------------------------------------------------------- diffs
function diffBox(rows, limit = 1500) {
  const box = h("div", {class: "lines"});
  let shown = 0;
  const more = () => {
    const next = rows.slice(shown, shown + limit);
    for (const [cls, text] of next) box.append(h("div", {class: "l " + cls}, text));
    shown += next.length;
    if (shown < rows.length) {
      const b = h("button", {class: "btn sm", onclick: () => { b.remove(); more(); }}, "Show " + (rows.length - shown) + " more lines");
      box.append(b);
    }
  };
  more();
  return h("div", {class: "diff"}, box);
}
// Line diff of two texts (an ACP "diff" tool content block).
function lineDiff(oldText, newText) {
  const a = oldText ? oldText.replace(/\n$/, "").split("\n") : [], b = newText ? newText.replace(/\n$/, "").split("\n") : [];
  let p = 0; while (p < a.length && p < b.length && a[p] === b[p]) p++;
  let q = 0; while (q < a.length - p && q < b.length - p && a[a.length - 1 - q] === b[b.length - 1 - q]) q++;
  const am = a.slice(p, a.length - q), bm = b.slice(p, b.length - q);
  let mid = [];
  if (am.length * bm.length <= 1e6) {
    const n = am.length, m = bm.length, L = new Uint32Array((n + 1) * (m + 1)), at = (i, j) => i * (m + 1) + j;
    for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--)
      L[at(i, j)] = am[i] === bm[j] ? L[at(i + 1, j + 1)] + 1 : Math.max(L[at(i + 1, j)], L[at(i, j + 1)]);
    let i = 0, j = 0;
    while (i < n || j < m) {
      if (i < n && j < m && am[i] === bm[j]) { mid.push([" ", am[i]]); i++; j++; }
      else if (i < n && (j >= m || L[at(i + 1, j)] >= L[at(i, j + 1)])) mid.push(["-", am[i++]]);
      else mid.push(["+", bm[j++]]);
    }
  } else {
    mid = am.map((l) => ["-", l]).concat(bm.map((l) => ["+", l]));
  }
  const all = a.slice(0, p).map((l) => [" ", l]).concat(mid, a.slice(a.length - q).map((l) => [" ", l]));
  const keep = new Uint8Array(all.length);
  all.forEach((r, i) => { if (r[0] !== " ") keep.fill(1, Math.max(0, i - 3), Math.min(all.length, i + 4)); });
  const rows = [];
  all.forEach((r, i) => {
    if (!keep[i]) { if (i === 0 || keep[i - 1]) rows.push(["hunk", "⋯"]); return; }
    rows.push([r[0] === "+" ? "add" : r[0] === "-" ? "del" : "", r[0] + r[1]]);
  });
  return rows;
}
// Splits a git patch into per-file sections keyed by the (new) path.
function parsePatch(patch) {
  const files = new Map();
  let rows = null, names = null, inHunk = false;
  const unq = (s) => {
    s = s.replace(/\t$/, "");
    if (s.startsWith('"') && s.endsWith('"')) {
      s = s.slice(1, -1).replace(/(\\[0-7]{3})+/g, (seq) => new TextDecoder().decode(new Uint8Array(seq.slice(1).split("\\").map((o) => parseInt(o, 8)))))
        .replace(/\\(["\\tn])/g, (_, c) => c === "t" ? "\t" : c === "n" ? "\n" : c);
    }
    return s;
  };
  const strip = (s) => unq(s).replace(/^[ab]\//, "");
  const done = () => {
    if (!rows) return;
    const key = names.to || names.from || names.head;
    if (key) files.set(key, rows);
  };
  for (const line of (patch || "").replace(/\n$/, "").split("\n")) {
    if (line.startsWith("diff --git ")) {
      done(); rows = []; inHunk = false;
      const m = / b\/(.*)$/.exec(line) || / "b\/(.*)"$/.exec(line);
      names = {head: m ? m[1] : ""};
      continue;
    }
    if (!rows) { rows = []; names = {head: ""}; }
    if (line.startsWith("@@")) { inHunk = true; rows.push(["hunk", line]); continue; }
    if (!inHunk) {
      if (line.startsWith("+++ ")) { if (line !== "+++ /dev/null") names.to = strip(line.slice(4)); continue; }
      if (line.startsWith("--- ")) { if (line !== "--- /dev/null") names.from = strip(line.slice(4)); continue; }
      if (line.startsWith("rename to ")) names.to = unq(line.slice(10));
      if (!line.startsWith("index ")) rows.push(["meta", line]);
      continue;
    }
    rows.push([line[0] === "+" ? "add" : line[0] === "-" ? "del" : line[0] === "\\" ? "meta" : "", line]);
  }
  done();
  return files;
}

// ---------------------------------------------------------------- API
function signedOut() { location.href = "/"; }
async function api(method, path, body) {
  const opt = {method, headers: {}, credentials: "same-origin"};
  if (method !== "GET") { opt.headers["Content-Type"] = "application/json"; opt.body = JSON.stringify(body || {}); }
  let res;
  try { res = await fetch("/api" + path, opt); } catch (_) { throw new Error("Can't reach the server."); }
  let data = {};
  try { data = await res.json(); } catch (_) {}
  if (res.status === 401 || (res.status === 403 && data.code === "password_change")) { signedOut(); throw new Error("signed out"); }
  if (!res.ok) { const e = new Error(data.error || res.statusText || "HTTP " + res.status); e.status = res.status; throw e; }
  return data;
}
const wsPath = (id, rest = "") => "/workspaces/" + encodeURIComponent(id) + rest;
// Runs an action with its button disabled, reporting errors as a toast.
async function busy(btn, fn) {
  if (btn) btn.disabled = true;
  try { return await fn(); }
  catch (e) { toast(e.message, true); return undefined; }
  finally { if (btn) btn.disabled = false; }
}

// ---------------------------------------------------------------- state
const S = {
  config: null, me: null, github: null,
  list: [], archived: false, envs: [], trustedHosts: [],
  cur: null,        // the open chat (see openChat)
  drafts: new Map(), // workspace id -> {text, images}
};

// ---------------------------------------------------------------- dialogs
function dialog(title, onClose) {
  const body = h("div", {class: "bd"}), foot = h("div", {class: "ft"});
  const titleEl = h("h3", {}, title);
  const d = h("dialog", {"aria-label": title},
    h("div", {class: "hd"}, titleEl, h("button", {class: "icon", "aria-label": "Close", onclick: () => d.close()}, "×")),
    body, foot);
  d.addEventListener("close", () => { d.remove(); if (onClose) onClose(); });
  d.addEventListener("mousedown", (e) => { if (e.target === d) d.close(); });
  document.body.append(d);
  d.showModal();
  return {el: d, body, foot, title: titleEl, close: () => d.close()};
}
function confirmDialog(title, text, label, fn) {
  const d = dialog(title);
  fill(d.body, h("p", {}, text));
  const ok = h("button", {class: "btn danger", onclick: () => busy(ok, async () => { await fn(); d.close(); })}, label);
  fill(d.foot, h("button", {class: "btn", onclick: d.close}, "Cancel"), ok);
}
function field(label, control, hint) {
  const id = control.id || (control.id = "f" + (field.n = (field.n || 0) + 1));
  return h("div", {class: "field"}, h("label", {for: id}, label), control, hint ? h("div", {class: "hint"}, hint) : null);
}

// ---------------------------------------------------------------- popup menu
let popup = null;
function closePopup() { if (popup) { popup.remove(); popup = null; } }
function openMenu(anchor, items) {
  closePopup();
  popup = h("div", {class: "menu popmenu", role: "menu"}, items.filter(Boolean).map(([label, fn, cls]) =>
    h("button", {class: cls, role: "menuitem", onclick: () => { closePopup(); fn(); }}, label)));
  // an open dialog is in the top layer; this page's menus are never inside one
  document.body.append(popup);
  const r = anchor.getBoundingClientRect();
  popup.style.left = Math.max(8, Math.min(r.right - popup.offsetWidth, innerWidth - popup.offsetWidth - 8)) + "px";
  popup.style.top = (r.bottom + popup.offsetHeight + 8 > innerHeight ? r.top - popup.offsetHeight - 4 : r.bottom + 4) + "px";
}
document.addEventListener("pointerdown", (e) => { if (popup && !popup.contains(e.target)) closePopup(); });
document.addEventListener("keydown", (e) => {
  if (e.key !== "Escape") return;
  if (popup) closePopup();
  else if (!document.querySelector("dialog[open]")) { setSide(false); if (matchMedia("(max-width:1150px)").matches) setPanel(false, false); }
});

// ---------------------------------------------------------------- drawers
function backdrop() {
  const side = $("#side").classList.contains("open");
  const panel = !$("#panel").hidden && matchMedia("(max-width:1150px)").matches;
  $("#backdrop").hidden = !(side || panel);
}
function setSide(open) { $("#side").classList.toggle("open", open); backdrop(); }
function setPanel(open, remember = true) {
  $("#panel").hidden = !open || !S.cur;
  if (remember && !matchMedia("(max-width:1150px)").matches) store("panel", open ? "1" : "0");
  const b = $("#panelBtn");
  if (b) { b.classList.toggle("on", !$("#panel").hidden); b.setAttribute("aria-expanded", String(!$("#panel").hidden)); }
  backdrop();
  if (!$("#panel").hidden) loadTab();
}

// ---------------------------------------------------------------- session list
const STATUS = {creating: "Creating", setup: "Setting up", idle: "Idle", running: "Running", waiting: "Waiting for approval", stopped: "Stopped", error: "Error"};
const dot = (s) => h("span", {class: "dot " + (STATUS[s] ? s : ""), title: STATUS[s] || s, "aria-label": STATUS[s] || s, role: "img"});
const titleOf = (w) => w.title || w.repo || "Untitled session";

let listSeq = 0;
async function loadList() {
  const n = ++listSeq, arch = S.archived;
  const d = await api("GET", "/workspaces" + (arch ? "?archived=1" : ""));
  if (n !== listSeq) return;
  S.list = (d.workspaces || []).filter((w) => !!w.archived === arch).sort((a, b) => (b.updated_at || 0) - (a.updated_at || 0));
  const c = S.cur;
  if (c) {
    const w = S.list.find((x) => x.id === c.id);
    if (w) { c.ws = w; renderHead(); renderState(); }
  }
  renderList();
}
let listKey = "";
function renderList() {
  const cur = S.cur && S.cur.id;
  const key = JSON.stringify([cur, S.archived, S.list.map((w) => [w.id, titleOf(w), w.repo, w.status, w.pull_number])]);
  if (key === listKey) return;
  listKey = key;
  $("#listTitle").textContent = S.archived ? "Archived" : "Sessions";
  fill($("#sessList"), S.list.length ? S.list.map((w) => h("div", {class: "sess" + (w.id === cur ? " on" : "")},
    h("a", {href: "#/s/" + encodeURIComponent(w.id), "aria-current": w.id === cur ? "page" : null, onclick: () => setSide(false)},
      dot(w.status),
      h("div", {class: "t"}, h("div", {class: "n"}, titleOf(w)),
        h("div", {class: "sub"}, (w.repo || "no repository") + (w.pull_number ? " · #" + w.pull_number : "")))),
    h("button", {class: "icon", "aria-label": "Session actions", onclick: (e) => sessionMenu(e.currentTarget, w)}, "⋯")))
    : h("div", {class: "empty"}, S.archived ? "Nothing archived." : "No sessions yet."));
}
function sessionMenu(anchor, w, extra = []) {
  openMenu(anchor, [
    ["Rename", () => renameDialog(w)],
    [w.archived ? "Unarchive" : "Archive", () => busy(null, async () => { apply(await api("PATCH", wsPath(w.id), {archived: !w.archived})); await loadList(); })],
    ...extra,
    ["Delete", () => confirmDialog("Delete session", "Delete “" + titleOf(w) + "” and its workspace? Work that was not pushed is lost.", "Delete", async () => {
      await api("DELETE", wsPath(w.id));
      S.drafts.delete(w.id);
      if (S.cur && S.cur.id === w.id) location.hash = "#/";
      await loadList();
    }), "danger"],
  ]);
}
function renameDialog(w) {
  const d = dialog("Rename session");
  const input = h("input", {class: "in", value: w.title || "", maxlength: 200});
  const save = h("button", {class: "btn pri", type: "submit", form: "renameForm"}, "Save");
  fill(d.body, h("form", {id: "renameForm", onsubmit: (e) => {
    e.preventDefault();
    busy(save, async () => { apply(await api("PATCH", wsPath(w.id), {title: input.value.trim()})); await loadList(); d.close(); });
  }}, field("Title", input)));
  fill(d.foot, h("button", {class: "btn", onclick: d.close}, "Cancel"), save);
  input.select();
}
// Takes a fresh Workspace object from a PATCH or GET.
function apply(w) {
  if (!w || !w.id) return;
  const i = S.list.findIndex((x) => x.id === w.id);
  if (i >= 0) S.list[i] = w;
  if (S.cur && S.cur.id === w.id) { S.cur.ws = w; renderHead(); renderState(); }
  renderList();
}

// ---------------------------------------------------------------- composer
const IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];
const MAX_IMAGE = 5 * 1024 * 1024, MAX_IMAGES = 8;
// Previews are drawn on a canvas: the CSP allows no data: or blob: images.
function thumb(img) {
  const c = h("canvas", {width: 64, height: 64, role: "img", "aria-label": img.name});
  createImageBitmap(img.file).then((bm) => {
    const s = Math.max(64 / bm.width, 64 / bm.height);
    c.getContext("2d").drawImage(bm, (64 - bm.width * s) / 2, (64 - bm.height * s) / 2, bm.width * s, bm.height * s);
    bm.close();
  }).catch(() => c.getContext("2d").fillText("image", 18, 36));
  return c;
}
const base64 = (file) => new Promise((ok, no) => {
  const r = new FileReader();
  r.onload = () => ok(String(r.result).split(",")[1] || "");
  r.onerror = () => no(new Error("Can't read " + file.name));
  r.readAsDataURL(file);
});
// opts: {placeholder, onSend(text, images) -> bool, commands(), onInput, bar: [nodes]}
function composer(opts) {
  let images = [], sel = 0, matches = [];
  const ta = h("textarea", {placeholder: opts.placeholder, rows: 1, "aria-label": "Message"});
  const thumbs = h("div", {class: "thumbs", hidden: true});
  const slash = h("div", {class: "menu slash", role: "listbox", hidden: true});
  const file = h("input", {type: "file", accept: IMAGE_TYPES.join(","), multiple: true, hidden: true,
    onchange: () => { addFiles(file.files); file.value = ""; }});
  const extra = h("span", {class: "btnrow extra"});
  const stop = h("button", {class: "btn sm danger", type: "button", hidden: true}, "■ Stop");
  const send = h("button", {class: "btn sm pri", type: "button", onclick: () => submit()}, opts.sendLabel || "Send");
  const bar = h("div", {class: "cbar"},
    h("button", {class: "btn sm", type: "button", title: "Attach images", "aria-label": "Attach images", onclick: () => file.click()}, "＋ Image"),
    extra, h("span", {class: "grow"}), stop, send);
  const el = h("div", {class: "composer"}, slash, thumbs, ta, bar, file);
  const grow = () => { ta.style.height = "auto"; ta.style.height = Math.min(220, Math.max(opts.minHeight || 44, ta.scrollHeight + 2)) + "px"; };
  const drawThumbs = () => {
    thumbs.hidden = !images.length;
    fill(thumbs, images.map((im, i) => h("div", {class: "thumb", title: im.name}, thumb(im),
      h("button", {type: "button", "aria-label": "Remove " + im.name, onclick: () => { images.splice(i, 1); drawThumbs(); }}, "×"))));
  };
  function addFiles(list) {
    for (const f of list) {
      if (!IMAGE_TYPES.includes(f.type)) toast("Only PNG, JPEG, GIF and WebP images can be attached.", true);
      else if (f.size > MAX_IMAGE) toast("Images must be 5 MB or smaller.", true);
      else if (images.length >= MAX_IMAGES) toast("At most " + MAX_IMAGES + " images.", true);
      else images.push({file: f, name: f.name || "pasted image", mime_type: f.type});
    }
    drawThumbs();
  }
  function drawSlash() {
    const m = /^\/(\S*)$/.exec(ta.value);
    const all = (opts.commands && opts.commands()) || [];
    matches = m ? all.filter((c) => c.name.toLowerCase().includes(m[1].toLowerCase()))
      .sort((a, b) => b.name.startsWith(m[1]) - a.name.startsWith(m[1])).slice(0, 50) : [];
    slash.hidden = !matches.length;
    sel = Math.min(sel, Math.max(0, matches.length - 1));
    fill(slash, matches.map((c, i) => h("button", {type: "button", role: "option", class: i === sel ? "on" : "", "aria-selected": String(i === sel),
      onpointerdown: (e) => e.preventDefault(), onclick: () => complete(c)},
      h("b", {}, "/" + c.name), h("span", {}, c.description || (c.input && c.input.hint) || ""))));
    if (matches.length) slash.children[sel].scrollIntoView({block: "nearest"});
  }
  function complete(c) { ta.value = "/" + c.name + " "; slash.hidden = true; matches = []; ta.focus(); grow(); }
  let sending = false;
  async function submit() {
    const text = ta.value.trim();
    if (sending || (!text && !images.length && !opts.allowEmpty)) return;
    sending = true; send.disabled = true;
    const kept = {value: ta.value, images};
    try {
      const payload = await Promise.all(images.map(async (i) => ({mime_type: i.mime_type, data: await base64(i.file)})));
      ta.value = ""; images = []; drawThumbs(); grow(); slash.hidden = true;
      await opts.onSend(text, payload);
    } catch (e) {
      // give the text back unless something new has been typed meanwhile
      if (!ta.value && !images.length) { ta.value = kept.value; images = kept.images; drawThumbs(); grow(); }
      toast(e.message, true);
    } finally { sending = false; send.disabled = false; }
  }
  ta.addEventListener("input", () => { grow(); sel = 0; drawSlash(); });
  ta.addEventListener("keydown", (e) => {
    if (e.isComposing) return;
    if (!slash.hidden) {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") { e.preventDefault(); sel = (sel + (e.key === "ArrowDown" ? 1 : matches.length - 1)) % matches.length; drawSlash(); return; }
      if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); slash.hidden = true; return; }
      if (e.key === "Tab" || (e.key === "Enter" && !e.shiftKey && ta.value !== "/" + matches[sel].name)) { e.preventDefault(); complete(matches[sel]); return; }
    }
    if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); submit(); }
  });
  ta.addEventListener("blur", () => { slash.hidden = true; });
  ta.addEventListener("paste", (e) => {
    const files = [...(e.clipboardData ? e.clipboardData.files : [])].filter((f) => f.type.startsWith("image/"));
    if (files.length) { e.preventDefault(); addFiles(files); }
  });
  el.addEventListener("dragover", (e) => { if (e.dataTransfer.types.includes("Files")) { e.preventDefault(); el.classList.add("drag"); } });
  el.addEventListener("dragleave", () => el.classList.remove("drag"));
  el.addEventListener("drop", (e) => { e.preventDefault(); el.classList.remove("drag"); addFiles(e.dataTransfer.files); });
  return {
    el, ta, extra, stop, send, grow,
    refresh: drawSlash,
    get: () => ({text: ta.value, images}),
    set: (d) => { ta.value = d ? d.text : ""; images = d ? d.images : []; drawThumbs(); grow(); },
  };
}

// ---------------------------------------------------------------- repo picker
// A search box over GET /github/repos. value() is "owner/name" or "" (none).
function repoPicker(initial, onPick) {
  let value = initial || "", results = [], sel = 0, seq = 0, timer = 0;
  const input = h("input", {class: "in", type: "search", autocomplete: "off", role: "combobox", "aria-expanded": "false", placeholder: "Search repositories…", value: value || "No repository"});
  const menu = h("div", {class: "menu", role: "listbox", hidden: true});
  const el = h("div", {class: "picker"}, input, menu);
  const connected = () => S.github && S.github.connected;
  const close = () => { menu.hidden = true; input.setAttribute("aria-expanded", "false"); input.value = value || "No repository"; clearTimeout(timer); seq++; };
  const pick = (name, repo) => { value = name; close(); if (onPick) onPick(name, repo); };
  const draw = (note) => {
    const items = [{full_name: "", label: "No repository (empty scratch workspace)"}, ...results];
    fill(menu, items.map((r, i) => h("button", {type: "button", role: "option", class: i === sel ? "on" : "",
      onpointerdown: (e) => e.preventDefault(), onclick: () => pick(r.full_name, r)},
      r.label || r.full_name, r.private ? h("span", {class: "sub"}, " · private") : null,
      r.description ? h("div", {class: "sub ellip"}, r.description) : null)),
      note ? h("div", {class: "none"}, note) : null);
    menu.hidden = false; input.setAttribute("aria-expanded", "true");
  };
  const search = (q) => {
    clearTimeout(timer);
    const n = ++seq;
    if (!connected()) { results = []; draw("Connect GitHub to list your repositories."); return; }
    draw("Searching…");
    timer = setTimeout(async () => {
      try {
        const d = await api("GET", "/github/repos?q=" + encodeURIComponent(q));
        if (n !== seq) return;
        results = d.repos || []; sel = q && results.length ? 1 : 0;
        draw(results.length ? "" : "No matching repositories.");
      } catch (e) { if (n === seq) { results = []; draw(e.message); } }
    }, q ? 250 : 0);
  };
  input.addEventListener("focus", () => { input.value = ""; sel = 0; search(""); });
  input.addEventListener("input", () => search(input.value.trim()));
  input.addEventListener("blur", close);
  input.addEventListener("keydown", (e) => {
    if (menu.hidden) return;
    const n = results.length + 1;
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault(); sel = (sel + (e.key === "ArrowDown" ? 1 : n - 1)) % n;
      [...menu.querySelectorAll("button")].forEach((b, i) => b.classList.toggle("on", i === sel));
      menu.querySelectorAll("button")[sel].scrollIntoView({block: "nearest"});
    } else if (e.key === "Enter") {
      e.preventDefault();
      const r = sel ? results[sel - 1] : null;
      pick(r ? r.full_name : "", r); input.blur();
    } else if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); input.blur(); }
  });
  return {el, input, value: () => value, set: (v) => { value = v; input.value = v || "No repository"; }};
}
// Fills a branch <select> for repo; keeps `want` when it exists.
function branchSelect() {
  const sel = h("select", {class: "in"});
  let seq = 0;
  sel.load = async (repo, want) => {
    const n = ++seq;
    sel.disabled = true;
    if (!repo) { fill(sel, option("", "—")); return; }
    fill(sel, option(want || "", want || "Loading…"));
    const [owner, name] = repo.split("/");
    try {
      const d = await api("GET", "/github/repos/" + encodeURIComponent(owner) + "/" + encodeURIComponent(name || "") + "/branches");
      if (n !== seq) return;
      const pick = (d.branches || []).includes(want) ? want : d.default_branch;
      const list = d.branches || [];
      if (pick && !list.includes(pick)) list.unshift(pick);
      fill(sel, list.map((b) => option(b, b, b === pick)));
      sel.disabled = false;
    } catch (e) { if (n === seq) { fill(sel, option(want || "", want || "default branch")); sel.disabled = false; toast(e.message, true); } }
  };
  return sel;
}
function envOptions(sel, current) {
  fill(sel, option("", "Default", !current), S.envs.map((e) => option(e.id, e.name + " (" + e.network + " network)", e.id === current)));
}
async function loadEnvs() {
  const d = await api("GET", "/environments");
  S.envs = d.environments || []; S.trustedHosts = d.trusted_hosts || [];
}

// ---------------------------------------------------------------- new session
let newForm = null;
function buildNew() {
  const ghSlot = h("div");
  const branch = branchSelect();
  const repo = repoPicker(store("repo") || "", (name, r) => branch.load(name, r && r.default_branch));
  const agents = (S.config && S.config.agents) || [];
  const agent = h("select", {class: "in"}, agents.map((a) => option(a, a, a === store("agent"))));
  const model = h("input", {class: "in", placeholder: "Agent default", value: store("model") || "", autocomplete: "off", spellcheck: "false"});
  const env = h("select", {class: "in"});
  const mode = h("select", {class: "in"},
    option("ask", "Ask before actions", store("mode") !== "auto"),
    option("auto", "Auto-approve", store("mode") === "auto"));
  const comp = composer({
    placeholder: "Describe the task… (Enter to start, Shift+Enter for a new line)", sendLabel: "Start session", allowEmpty: true, minHeight: 100,
    onSend: async (text, images) => {
      const r = repo.value();
      if (r && !(S.github && S.github.connected)) throw new Error("Connect GitHub first, or choose “No repository”.");
      if (!agent.value) throw new Error("No agent is available on this server.");
      const body = {repo: r, base_branch: r ? branch.value : "", agent: agent.value, permission_mode: mode.value};
      if (model.value.trim()) body.model = model.value.trim();
      if (env.value) body.environment_id = env.value;
      // images only travel with /prompt, so then the first prompt follows the create
      if (!images.length && text) body.prompt = text;
      const w = await api("POST", "/workspaces", body);
      store("repo", r); store("agent", agent.value); store("model", model.value.trim()); store("mode", mode.value); store("env", env.value);
      if (images.length) {
        try { await api("POST", wsPath(w.id, "/prompt"), {text, images}); }
        catch (e) { S.drafts.set(w.id, {text, images: []}); toast("Session created, but the message was not sent: " + e.message, true); }
      }
      if (S.archived) { S.archived = false; $("#archToggle").checked = false; }
      location.hash = "#/s/" + encodeURIComponent(w.id);
      loadList().catch(() => {});
    },
  });
  const form = h("div", {class: "card newcard"},
    h("div", {class: "row"},
      h("div", {class: "field"}, h("label", {for: "newRepo"}, "Repository"), repo.el),
      field("Base branch", branch)),
    h("div", {class: "row"},
      field("Agent", agent),
      field("Model", model, "Optional.")),
    h("div", {class: "row"},
      h("div", {class: "field"}, h("label", {for: "newEnv"}, "Environment"),
        h("div", {class: "inline"}, env, h("button", {class: "btn", type: "button", onclick: envDialog}, "Manage…"))),
      field("Permissions", mode)));
  env.id = "newEnv"; repo.input.id = "newRepo";
  fill($("#newBody"),
    h("div", {class: "hero"}, h("h2", {}, "Start a cloud session"),
      h("p", {}, "The agent works on your repository in an isolated workspace on the server. You review the changes, then push and open a pull request.")),
    ghSlot, form, comp.el);
  newForm = {
    refresh() {
      fill(ghSlot, S.github && S.github.connected ? null : h("div", {class: "card newcard"}, githubPanel()));
    },
    envs() { envOptions(env, env.value || store("env")); },
    comp,
  };
  newForm.refresh(); newForm.envs();
  branch.load(repo.value());
}
function showNew() {
  show("newView");
  $("#pageTitle").textContent = "New session";
  $("#pageSub").textContent = "";
  fill($("#topActs"));
  if (!newForm) buildNew();
  else { newForm.refresh(); newForm.envs(); }
  if (!mobile()) newForm.comp.ta.focus();
}

// ---------------------------------------------------------------- GitHub
async function loadGitHub() {
  try { S.github = await api("GET", "/github"); }
  catch (e) { S.github = {connected: false}; toast(e.message, true); }
  renderGitHubButton();
}
function renderGitHubButton() {
  const g = S.github || {};
  $("#ghBtn").textContent = g.connected ? "@" + g.login : "GitHub";
  $("#ghBtn").title = g.connected ? "GitHub account" : "Connect GitHub";
}
let pollTimer = 0, pollGen = 0;
function stopPoll() { clearTimeout(pollTimer); pollGen++; }
function githubChanged() {
  renderGitHubButton();
  if (newForm) { newForm.refresh(); }
}
// The connect panel: paste a token, or sign in with a device code.
function githubPanel(onDone) {
  const box = h("div");
  const done = async () => { await loadGitHub(); githubChanged(); toast("GitHub connected"); if (onDone) onDone(); };
  const token = h("input", {class: "in", type: "password", autocomplete: "off", placeholder: "github_pat_… or ghp_…", required: true});
  const save = h("button", {class: "btn pri", type: "submit"}, "Connect");
  const device = h("div");
  const start = h("button", {class: "btn", type: "button"}, "Sign in with a device code");
  start.addEventListener("click", () => busy(start, async () => {
    stopPoll();
    const d = await api("POST", "/github/device", {});
    const status = h("div", {class: "inline sub"}, h("span", {class: "spin"}), "Waiting for authorization…");
    fill(device, h("div", {class: "sub"}, "Open ", extLink(d.verification_uri, str(d.verification_uri)), " and enter this code"),
      h("div", {class: "code"}, str(d.user_code)), status);
    const gen = pollGen, until = Date.now() + (d.expires_in || 900) * 1000;
    let interval = d.interval || 5;
    const poll = async () => {
      if (gen !== pollGen || !box.isConnected) return;
      if (Date.now() > until) { fill(device, h("div", {class: "note warn"}, "The code expired. Start again.")); return; }
      try {
        const r = await api("POST", "/github/device/poll", {});
        if (gen !== pollGen) return;
        if (r.status === "connected") { await done(); return; }
        interval = r.interval || interval;
      } catch (e) { if (gen === pollGen) fill(device, h("div", {class: "note bad"}, e.message)); return; }
      pollTimer = setTimeout(poll, interval * 1000);
    };
    pollTimer = setTimeout(poll, interval * 1000);
  }));
  fill(box,
    h("h3", {}, "Connect GitHub"),
    h("p", {class: "sub"}, "Needed to clone repositories, push branches and open pull requests. The token stays on the server; workspaces never see it."),
    h("form", {onsubmit: (e) => {
      e.preventDefault();
      busy(save, async () => { await api("PUT", "/github/token", {token: token.value.trim()}); token.value = ""; stopPoll(); await done(); });
    }}, field("Personal access token", token, "Fine-grained: Contents and Pull requests read/write on the repositories you want to use."),
      h("div", {class: "btnrow"}, save, S.config && S.config.device_flow ? start : null)),
    device);
  return box;
}
function githubDialog() {
  const d = dialog("GitHub", stopPoll);
  const g = S.github || {};
  if (!g.connected) { fill(d.body, githubPanel(d.close)); return; }
  const off = h("button", {class: "btn danger"}, "Disconnect");
  off.addEventListener("click", () => busy(off, async () => {
    await api("DELETE", "/github"); await loadGitHub(); githubChanged(); d.close(); toast("GitHub disconnected");
  }));
  fill(d.body, h("p", {}, "Connected as ", h("b", {}, "@" + g.login), g.name ? " (" + g.name + ")" : "", "."),
    h("p", {class: "sub"}, g.method === "device" ? "Signed in with a device code." : "Using a personal access token."));
  fill(d.foot, off, h("button", {class: "btn", onclick: d.close}, "Close"));
}

// ---------------------------------------------------------------- environments
function envDialog() {
  const d = dialog("Environments", () => { if (newForm) newForm.envs(); });
  const listView = () => {
    d.title.textContent = "Environments";
    fill(d.body, h("p", {class: "sub"}, "An environment sets a workspace's network access, variables and setup script."),
      S.envs.length ? S.envs.map((e) => h("div", {class: "entry"},
        h("div", {class: "grow"}, h("b", {}, e.name), h("div", {class: "sub"}, e.network + " network" + (e.setup_script ? " · setup script" : ""))),
        h("button", {class: "btn sm", onclick: () => edit(e)}, "Edit"))) : h("div", {class: "empty"}, "No environments yet."));
    fill(d.foot, h("button", {class: "btn", onclick: d.close}, "Close"), h("button", {class: "btn pri", onclick: () => edit(null)}, "+ New environment"));
  };
  const edit = (e) => {
    d.title.textContent = e ? "Edit environment" : "New environment";
    const name = h("input", {class: "in", value: e ? e.name : "", required: true, maxlength: 80});
    const net = h("select", {class: "in"}, [["none", "None — no internet"], ["trusted", "Trusted — package registries"], ["custom", "Custom — listed hosts"], ["full", "Full — any host"]]
      .map(([v, l]) => option(v, l, (e ? e.network : "trusted") === v)));
    const hosts = h("textarea", {class: "in mono", placeholder: "example.com\n*.internal.example", spellcheck: "false"});
    hosts.value = e ? (e.hosts || []).join("\n") : "";
    const hostsField = field("Allowed hosts", hosts, "One per line.");
    const trusted = h("div", {class: "note"}, "Trusted hosts: " + (S.trustedHosts.join(", ") || "none"));
    const vars = h("textarea", {class: "in mono", placeholder: "NODE_ENV=development", spellcheck: "false"});
    vars.value = e ? Object.entries(e.env || {}).map(([k, v]) => k + "=" + v).join("\n") : "";
    const script = h("textarea", {class: "in mono", placeholder: "npm ci", spellcheck: "false"});
    script.value = e ? e.setup_script || "" : "";
    const sync = () => { hostsField.hidden = net.value !== "custom"; trusted.hidden = net.value !== "trusted"; };
    net.addEventListener("change", sync);
    const save = h("button", {class: "btn pri", type: "submit", form: "envForm"}, "Save");
    fill(d.body, h("form", {id: "envForm", onsubmit: (ev) => {
      ev.preventDefault();
      busy(save, async () => {
        const env = {};
        for (const line of vars.value.split("\n")) {
          if (!line.trim()) continue;
          const k = line.indexOf("=");
          if (k < 1) throw new Error("Variables are KEY=value lines: " + line);
          env[line.slice(0, k).trim()] = line.slice(k + 1);
        }
        const body = {name: name.value.trim(), network: net.value, hosts: net.value === "custom" ? hosts.value.split(/[\s,]+/).filter(Boolean) : [], env, setup_script: script.value};
        if (e) await api("PUT", "/environments/" + encodeURIComponent(e.id), {id: e.id, ...body});
        else await api("POST", "/environments", body);
        await loadEnvs(); listView(); toast("Environment saved");
      });
    }}, field("Name", name), field("Network access", net), trusted, hostsField,
      field("Environment variables", vars, "Visible to everything in the workspace. Don't put secrets here."),
      field("Setup script", script, "Runs in the workspace after the clone.")));
    sync();
    const del = e && h("button", {class: "btn danger", type: "button"}, "Delete");
    if (del) del.addEventListener("click", () => confirmDialog("Delete environment", "Delete “" + e.name + "”?", "Delete", async () => {
      await api("DELETE", "/environments/" + encodeURIComponent(e.id)); await loadEnvs(); listView();
    }));
    fill(d.foot, del, h("button", {class: "btn", type: "button", onclick: listView}, "Back"), save);
  };
  fill(d.body, h("div", {class: "empty"}, h("span", {class: "spin"})));
  loadEnvs().then(listView, (e) => fill(d.body, h("div", {class: "note bad"}, e.message)));
}

// ---------------------------------------------------------------- schedules
function scheduleDialog() {
  const d = dialog("Schedules");
  let list = [];
  const load = async () => { const r = await api("GET", "/schedules"); list = r.schedules || []; };
  const path = (s) => "/schedules/" + encodeURIComponent(s.id);
  const listView = () => {
    d.title.textContent = "Schedules";
    fill(d.body, h("p", {class: "sub"}, "A schedule starts a new session with a prompt at set times (cron, UTC)."),
      list.length ? list.map((s) => {
        const on = h("input", {type: "checkbox", checked: s.enabled});
        on.addEventListener("change", () => busy(on, async () => {
          try { await api("PUT", path(s), {...s, enabled: on.checked}); } finally { await load(); listView(); }
        }));
        const run = h("button", {class: "btn sm"}, "Run now");
        run.addEventListener("click", () => busy(run, async () => {
          const r = await api("POST", path(s) + "/run", {});
          const id = r && r.id; // the Workspace it started
          await loadList();
          if (id) { d.close(); location.hash = "#/s/" + encodeURIComponent(id); } else { await load(); listView(); toast("Schedule started"); }
        }));
        const next = s.enabled && toDate(s.next_run);
        return h("div", {class: "entry"},
          h("div", {class: "grow"}, h("b", {}, s.name || "Unnamed"), " ", h("span", {class: "pill mono"}, s.cron),
            h("div", {class: "sub"}, (s.repo || "no repository") + " · " + s.agent),
            s.last_error ? h("div", {class: "sub minus"}, "Last run failed: " + str(s.last_error)) : null,
            h("div", {class: "sub"}, "Last run " + when(s.last_run) + (next ? " · next " + when(s.next_run) : ""),
              s.last_workspace_id ? [" · ", h("a", {href: "#/s/" + encodeURIComponent(s.last_workspace_id), onclick: d.close}, "open")] : null)),
          h("label", {class: "check"}, on, "Enabled"), run,
          h("button", {class: "btn sm", onclick: () => edit(s)}, "Edit"),
          h("button", {class: "btn sm danger", onclick: () => confirmDialog("Delete schedule", "Delete “" + (s.name || s.cron) + "”?", "Delete", async () => {
            await api("DELETE", path(s)); await load(); listView();
          })}, "Delete"));
      }) : h("div", {class: "empty"}, "No schedules yet."));
    fill(d.foot, h("button", {class: "btn", onclick: d.close}, "Close"), h("button", {class: "btn pri", onclick: () => edit(null)}, "+ New schedule"));
  };
  const edit = (s) => {
    d.title.textContent = s ? "Edit schedule" : "New schedule";
    const v = s || {cron: "0 6 * * 1-5", agent: (S.config.agents || [])[0], enabled: true};
    const name = h("input", {class: "in", value: v.name || "", required: true, maxlength: 120});
    const cron = h("input", {class: "in mono", value: v.cron, required: true, spellcheck: "false", pattern: "\\s*(\\S+\\s+){4}\\S+\\s*"});
    const prompt = h("textarea", {class: "in", required: true}); prompt.value = v.prompt || "";
    const branch = branchSelect();
    const repo = repoPicker(v.repo || "", (n, r) => branch.load(n, r && r.default_branch));
    const agents = [...new Set([...(S.config.agents || []), v.agent].filter(Boolean))];
    const agent = h("select", {class: "in"}, agents.map((a) => option(a, a, a === v.agent)));
    const model = h("input", {class: "in", value: v.model || "", placeholder: "Agent default"});
    const env = h("select", {class: "in"}); envOptions(env, v.environment_id);
    const enabled = h("input", {type: "checkbox", checked: v.enabled});
    const save = h("button", {class: "btn pri", type: "submit", form: "schedForm"}, "Save");
    repo.input.id = "schedRepo";
    fill(d.body, h("form", {id: "schedForm", onsubmit: (ev) => {
      ev.preventDefault();
      busy(save, async () => {
        const body = {name: name.value.trim(), cron: cron.value.trim().replace(/\s+/g, " "), prompt: prompt.value, repo: repo.value(),
          base_branch: repo.value() ? branch.value : "", agent: agent.value, model: model.value.trim(), environment_id: env.value, enabled: enabled.checked};
        if (s) await api("PUT", path(s), {...s, ...body}); else await api("POST", "/schedules", body);
        await load(); listView(); toast("Schedule saved");
      });
    }}, h("div", {class: "row"}, field("Name", name), field("Cron (UTC)", cron, "minute hour day month weekday")),
      field("Prompt", prompt),
      h("div", {class: "row"}, h("div", {class: "field"}, h("label", {for: "schedRepo"}, "Repository"), repo.el), field("Base branch", branch)),
      h("div", {class: "row"}, field("Agent", agent), field("Model", model)),
      field("Environment", env),
      h("label", {class: "check"}, enabled, "Enabled")));
    fill(d.foot, h("button", {class: "btn", type: "button", onclick: listView}, "Back"), save);
    branch.load(repo.value(), v.base_branch);
  };
  fill(d.body, h("div", {class: "empty"}, h("span", {class: "spin"})));
  Promise.all([load(), loadEnvs()]).then(listView, (e) => fill(d.body, h("div", {class: "note bad"}, e.message)));
}

// ---------------------------------------------------------------- chat
// Only the newest items stay in the DOM; older ones come back on demand.
const KEEP = 300;
let chatComposer = null;

function show(view) {
  for (const v of ["offView", "newView", "chatView"]) $("#" + v).hidden = v !== view;
}
function closeChat() {
  const c = S.cur;
  if (!c) return;
  S.drafts.set(c.id, chatComposer.get());
  c.closed = true;
  if (c.es) c.es.close();
  clearTimeout(c.retry); clearTimeout(c.flushTimer); clearTimeout(c.diffTimer);
  S.cur = null;
}
async function openChat(id) {
  if (S.cur && S.cur.id === id) return;
  closeChat();
  const c = S.cur = {
    id, ws: S.list.find((w) => w.id === id) || {id, title: "", repo: "", status: ""},
    seq: 0, queue: [], flushTimer: 0, flushCost: 0, es: null, retry: 0, backoff: 1000, closed: false,
    hidden: [], dirty: new Set(), tools: new Map(), perms: new Map(), open: null, plan: null, log: null,
    commands: [], configOptions: [], modes: null, usage: null, sawUser: false, queued: [], loaded: false,
    tab: null, loadedTabs: {}, shell: [], filesPath: "", shellBusy: false,
  };
  show("chatView");
  fill($("#items"), h("div", {class: "empty", id: "chatLoading"}, h("span", {class: "spin"})));
  $("#earlier").hidden = true; $("#jump").hidden = true;
  chatComposer.set(S.drafts.get(id));
  for (const t of ["changes", "pull", "files", "shell"]) fill($("#tab-" + t));
  renderHead(); renderState(); renderBar(); renderList();
  const wide = !matchMedia("(max-width:1150px)").matches;
  setPanel(wide && (store("panel") === "1" || (store("panel") == null && innerWidth >= 1280)), false);
  try {
    const w = await api("GET", wsPath(id));
    if (c.closed) return;
    c.ws = w;
  } catch (e) {
    if (c.closed) return;
    fill($("#items"), h("div", {class: "empty"}, h("h2", {}, "Can't open this session"), h("p", {}, e.message), h("a", {class: "btn", href: "#/"}, "New session")));
    return;
  }
  renderHead(); renderState(); selectTab("changes");
  connect(c);
  if (!mobile()) chatComposer.ta.focus();
}
function connect(c) {
  if (c.closed) return;
  const es = c.es = new EventSource("/api" + wsPath(c.id, "/events?after=" + c.seq));
  es.onopen = () => {
    c.backoff = 1000;
    // an empty history sends nothing: drop the spinner anyway
    setTimeout(() => { if (!c.closed) { const l = $("#chatLoading"); if (l) l.remove(); } }, 400);
  };
  es.onmessage = (m) => {
    let ev;
    try { ev = JSON.parse(m.data); } catch (_) { return; }
    if (!ev || typeof ev.seq !== "number" || ev.seq <= c.seq) return;
    c.seq = ev.seq;
    c.queue.push(ev);
    // back off when rendering is slow (a very long message still streaming)
    if (!c.flushTimer) c.flushTimer = setTimeout(() => flush(c), Math.min(1000, Math.max(40, 4 * c.flushCost)));
  };
  es.onerror = () => {
    // the browser reconnects by itself unless the response was not a stream
    if (es.readyState !== EventSource.CLOSED || c.closed) return;
    c.retry = setTimeout(async () => {
      try { await api("GET", "/me"); } catch (_) {}
      connect(c);
    }, c.backoff);
    c.backoff = Math.min(c.backoff * 2, 30000);
  };
}
const nearBottom = () => { const t = $("#timeline"); return t.scrollHeight - t.scrollTop - t.clientHeight < 60; };
const toBottom = () => { const t = $("#timeline"); t.scrollTop = t.scrollHeight; };
function flush(c) {
  c.flushTimer = 0;
  if (c.closed) return;
  const started = performance.now(), pinned = !c.loaded || nearBottom();
  const l = $("#chatLoading"); if (l) l.remove();
  for (const ev of c.queue.splice(0)) {
    try { handle(c, ev); } catch (e) { console.warn("event " + ev.seq + " skipped: " + e.message); }
  }
  for (const m of c.dirty) m.render();
  c.dirty.clear();
  c.loaded = true;
  renderState(); renderHead();
  if (pinned) { trim(c); toBottom(); } else $("#jump").hidden = false;
  c.flushCost = performance.now() - started;
}
function trim(c) {
  const items = $("#items");
  while (items.children.length > KEEP) { c.hidden.push(items.firstChild); items.firstChild.remove(); }
  earlierButton(c);
}
function earlierButton(c) {
  $("#earlier").hidden = !c.hidden.length;
  $("#earlier").textContent = "Show earlier messages (" + c.hidden.length + ")";
}
function showEarlier() {
  const c = S.cur, t = $("#timeline");
  if (!c) return;
  const before = t.scrollHeight - t.scrollTop;
  const batch = c.hidden.splice(-100);
  $("#items").prepend(...batch);
  earlierButton(c);
  t.scrollTop = t.scrollHeight - before;
}
// Appends a timeline item, ending any streaming message.
function push(c, el, keepOpen) {
  if (!keepOpen) c.open = null;
  $("#items").append(el);
  return el;
}
function message(c, kind, text, messageId) {
  let m = c.open;
  if (!m || m.kind !== kind || (messageId && m.messageId && messageId !== m.messageId)) {
    m = {kind, text: "", messageId};
    if (kind === "thought") {
      const body = h("div", {class: "body"}), det = h("details", {class: "think"}, h("summary", {}, h("span", {class: "caret"}), "Thinking"), body);
      m.el = det;
      m.render = () => { if (det.open) fill(body, markdown(m.text)); };
      det.addEventListener("toggle", m.render);
    } else {
      m.el = h("div", {class: "msg agent"});
      m.render = () => fill(m.el, markdown(m.text));
    }
    c.log = null;
    push(c, m.el);
    c.open = m;
  }
  m.text += text;
  c.dirty.add(m);
}
function blockText(b) {
  if (!b) return "";
  if (b.type === "text") return b.text || "";
  if (b.type === "resource_link") return "[" + (b.name || b.uri) + "]";
  if (b.type === "resource") return (b.resource && (b.resource.text || b.resource.uri)) || "";
  return "[" + (b.type || "content") + "]";
}
function handle(c, ev) {
  const d = ev.data || {};
  switch (ev.type) {
    case "user": {
      c.sawUser = true; c.plan = null; c.log = null;
      // the server announces a prompt when its turn starts: it left the queue
      const at = c.loaded && (!d.source || d.source === "user") ? c.queued.indexOf(str(d.text)) : -1;
      if (at >= 0) { c.queued.splice(at, 1); renderQueued(); }
      const source = d.source && d.source !== "user" ? {autofix: "Autofix", schedule: "Schedule", system: "System"}[d.source] || str(d.source) : "";
      const meta = [source, d.images ? d.images + (d.images === 1 ? " image" : " images") : ""].filter(Boolean).join(" · ");
      push(c, h("div", {class: "msg user"}, h("div", {class: "text"}, str(d.text)), meta ? h("div", {class: "meta"}, meta) : null));
      break;
    }
    case "acp": acp(c, d); break;
    case "session":
      if (d.configOptions) c.configOptions = d.configOptions;
      if (d.modes) c.modes = d.modes;
      renderBar();
      break;
    case "permission": permission(c, d); break;
    case "permission_resolved": resolved(c, d.request_id, d.option_id); break;
    case "turn_end": {
      c.open = null; c.plan = null; c.log = null;
      for (const [id, p] of c.perms) if (!p.done) resolved(c, id, "");
      if (d.error) push(c, h("div", {class: "note bad"}, "The turn failed: " + str(d.error)));
      else {
        const why = {cancelled: "Stopped", end_turn: "", max_tokens: "Stopped: token limit reached", max_turn_requests: "Stopped: request limit reached", refusal: "The agent declined to continue"};
        const label = Object.prototype.hasOwnProperty.call(why, d.stop_reason) ? why[d.stop_reason] : str(d.stop_reason);
        const at = toDate(ev.time);
        push(c, h("div", {class: "turn"}, (label || "Turn complete") + (at ? " · " + at.toLocaleTimeString([], {hour: "2-digit", minute: "2-digit"}) : "")));
      }
      changed(c);
      break;
    }
    case "status":
      if (d.status) c.ws = {...c.ws, status: d.status, status_detail: d.detail || ""};
      if (d.status === "error" && d.detail) push(c, h("div", {class: "note bad"}, str(d.detail)));
      // "idle" also shows between two queued turns, so it keeps the queue
      if (d.status === "stopped" || d.status === "error") { c.queued = []; renderQueued(); }
      if (d.status !== "setup" && d.status !== "creating" && c.log && c.log.stream !== "agent") c.log.el.open = false;
      break;
    case "log": logLine(c, d); break;
    case "git": {
      const what = {push: "Push", pr: "Pull request", commit: "Commit"}[d.action] || str(d.action);
      push(c, h("div", {class: "event"}, h("span", {class: "pill " + (d.ok ? "ok" : "bad")}, what + (d.ok ? " done" : " failed")),
        h("span", {}, str(d.detail)), d.url ? extLink(d.url, "Open") : null));
      changed(c);
      break;
    }
  }
}
function logLine(c, d) {
  const stream = d.stream === "clone" || d.stream === "setup" ? d.stream : "agent";
  let g = c.log;
  if (!g || g.stream !== stream || !g.el.isConnected) {
    const pre = h("pre");
    const el = h("details", {class: "logbox"}, h("summary", {}, h("span", {class: "caret"}), {clone: "Clone log", setup: "Setup log", agent: "Agent log"}[stream]), pre);
    el.open = stream !== "agent" && (c.ws.status === "creating" || c.ws.status === "setup");
    g = c.log = {stream, el, pre, size: 0};
    push(c, el);
  }
  const atEnd = g.pre.scrollHeight - g.pre.scrollTop - g.pre.clientHeight < 30;
  let text = stripAnsi(str(d.text));
  if (!text.endsWith("\n")) text += "\n";
  if (text.length > 100000) text = text.slice(-100000);
  g.pre.append(text); g.size += text.length;
  while (g.size > 200000 && g.pre.childNodes.length > 1) { g.size -= g.pre.firstChild.textContent.length; g.pre.firstChild.remove(); }
  if (atEnd) g.pre.scrollTop = g.pre.scrollHeight;
}
function acp(c, u) {
  switch (u.sessionUpdate) {
    case "agent_message_chunk": message(c, "agent", blockText(u.content), u.messageId); break;
    case "agent_thought_chunk": message(c, "thought", blockText(u.content), u.messageId); break;
    case "user_message_chunk": {
      // prompts arrive as "user" events; chunks matter only in histories without them
      if (c.sawUser) break;
      let m = c.open;
      if (!m || m.kind !== "userchunk") {
        const t = h("div", {class: "text"});
        push(c, h("div", {class: "msg user"}, t));
        m = c.open = {kind: "userchunk", t};
      }
      m.t.append(blockText(u.content));
      break;
    }
    case "tool_call":
    case "tool_call_update": tool(c, u); break;
    case "plan": plan(c, u.entries || []); break;
    case "available_commands_update":
      c.commands = (u.availableCommands || []).filter((x) => x && typeof x.name === "string");
      chatComposer.refresh();
      break;
    case "current_mode_update":
      if (c.modes) { c.modes = {...c.modes, currentModeId: u.currentModeId || u.modeId}; renderBar(); }
      break;
    case "config_option_update":
      if (u.configOptions) { c.configOptions = u.configOptions; renderBar(); }
      break;
    case "usage_update": c.usage = u; renderBar(); break;
  }
}
const TOOL_STATE = {pending: ["Pending", ""], in_progress: ["Running", "info"], completed: ["Done", "ok"], failed: ["Failed", "bad"]};
function toolContent(content) {
  const out = [];
  for (const item of content || []) {
    if (!item) continue;
    if (item.type === "diff") {
      out.push(h("div", {}, h("div", {class: "lbl2"}, str(item.path)), diffBox(lineDiff(item.oldText || "", item.newText || ""), 400)));
    } else if (item.type === "content") {
      const b = item.content || {};
      const text = clip(stripAnsi(blockText(b)), 40000);
      out.push(/^\s*(```|~~~)/.test(text) ? markdown(text) : h("pre", {}, text));
    } else if (item.type === "terminal") {
      out.push(h("div", {class: "sub"}, "Terminal " + str(item.terminalId)));
    }
  }
  return out;
}
function rawBlock(label, v) {
  if (v == null || (typeof v === "object" && !Object.keys(v).length) || v === "") return null;
  const cmd = v && typeof v === "object" && typeof v.command === "string" ? v.command : null;
  return h("div", {}, h("div", {class: "lbl2"}, label), h("pre", {}, clip(stripAnsi(cmd != null ? cmd : str(v)), 20000)));
}
function tool(c, u) {
  let t = c.tools.get(u.toolCallId);
  if (!t) {
    const kind = h("span", {class: "kind"}), title = h("span", {class: "ttl"}), state = h("span"), body = h("div", {class: "body"});
    const el = h("details", {class: "tool"}, h("summary", {}, h("span", {class: "caret"}), kind, title, state), body);
    t = {el, data: {}};
    t.render = () => {
      const x = t.data;
      kind.textContent = x.kind || "tool";
      title.textContent = str(x.title) || u.toolCallId;
      title.title = str(x.title);
      const [label, cls] = TOOL_STATE[x.status] || TOOL_STATE.pending;
      state.className = "pill " + cls; state.textContent = label;
      if (!el.open) { body.replaceChildren(); return; }
      const content = toolContent(x.content);
      const hasText = (x.content || []).some((i) => i && i.type !== "diff");
      const diffs = (x.content || []).some((i) => i && i.type === "diff");
      fill(body,
        diffs ? null : rawBlock("Input", x.rawInput),
        (x.locations || []).length && !diffs ? h("div", {class: "sub mono"}, x.locations.map((l) => str(l.path) + (l.line ? ":" + l.line : "")).join(", ")) : null,
        content,
        hasText || diffs ? null : rawBlock("Output", x.rawOutput));
      if (!body.childNodes.length) body.append(h("div", {class: "sub"}, "No details."));
    };
    el.addEventListener("toggle", t.render);
    c.tools.set(u.toolCallId, t);
    c.log = null;
    push(c, el);
  }
  for (const k of ["title", "kind", "status", "content", "rawInput", "rawOutput", "locations"]) if (u[k] != null) t.data[k] = u[k];
  c.dirty.add(t);
}
function plan(c, entries) {
  if (!c.plan) {
    c.plan = h("div", {class: "card plan"});
    push(c, c.plan);
  }
  const done = entries.filter((e) => e.status === "completed").length;
  fill(c.plan, h("h4", {}, "Plan", h("span", {}, done + " of " + entries.length + " done")),
    h("ul", {}, entries.map((e) => {
      const s = e.status === "completed" || e.status === "in_progress" ? e.status : "pending";
      return h("li", {class: s}, h("i", {"aria-label": s.replace("_", " ")}, s === "completed" ? "✓" : s === "in_progress" ? "●" : "○"), h("span", {}, str(e.content)));
    })));
}
function permission(c, d) {
  const call = d.toolCall || {}, known = c.tools.get(call.toolCallId);
  const x = {...(known ? known.data : {}), ...call};
  const buttons = h("div", {class: "btnrow"});
  const el = h("div", {class: "card perm"},
    h("h4", {}, "Permission needed: " + (str(x.title) || x.kind || "tool call")),
    h("div", {class: "detail"}, rawBlock("Input", x.rawInput), toolContent(x.content)),
    buttons);
  const p = {el, buttons, options: d.options || [], done: false};
  for (const o of p.options) {
    const allow = String(o.kind || "").startsWith("allow");
    const b = h("button", {class: "btn" + (o.kind === "allow_once" ? " pri" : allow ? "" : " danger")}, str(o.name || o.optionId));
    b.addEventListener("click", async () => {
      for (const n of buttons.children) n.disabled = true;
      try { await api("POST", wsPath(c.id, "/permission"), {request_id: d.request_id, option_id: o.optionId}); }
      catch (e) { toast(e.message, true); if (!p.done) for (const n of buttons.children) n.disabled = false; }
    });
    buttons.append(b);
  }
  c.perms.set(d.request_id, p);
  c.log = null;
  push(c, el);
}
function resolved(c, requestID, optionID) {
  const p = c.perms.get(requestID);
  if (!p || p.done) return;
  p.done = true;
  const o = p.options.find((x) => x.optionId === optionID);
  const allow = o && String(o.kind || "").startsWith("allow");
  p.el.classList.add("done");
  fill(p.buttons, h("span", {class: "pill " + (!optionID ? "" : allow ? "ok" : "bad")}, optionID ? str(o ? o.name : optionID) : "Cancelled"));
}

// ------------------------------- header, state, composer bar
function renderHead() {
  const c = S.cur;
  if (!c) return;
  const w = c.ws;
  $("#pageTitle").textContent = titleOf(w);
  document.title = titleOf(w) + " · sub2agent";
  const status = w.status ? h("span", {}, dot(w.status), " " + (STATUS[w.status] || w.status)) : null;
  const where = [w.repo || "no repository", w.branch ? w.branch + (w.base_branch ? " ← " + w.base_branch : "") : "", w.agent, w.model].filter(Boolean).join(" · ");
  fill($("#pageSub"), status, (status ? " · " : "") + where);
  $("#pageSub").title = where + (w.status_detail ? " · " + w.status_detail : "");
  const key = JSON.stringify([w.id, w.pull_url, w.pull_number, w.archived, w.status]);
  if ($("#topActs").dataset.key === key && $("#panelBtn")) return;
  $("#topActs").dataset.key = key;
  const open = !$("#panel").hidden;
  fill($("#topActs"),
    w.pull_url ? extLink(w.pull_url, "PR #" + (w.pull_number || ""), "btn sm wide") : null,
    h("button", {class: "btn sm" + (open ? " on" : ""), id: "panelBtn", "aria-expanded": String(open), onclick: () => setPanel($("#panel").hidden)}, "Details"),
    h("button", {class: "icon", "aria-label": "Session actions", onclick: (e) => {
      const cur = c.ws;
      sessionMenu(e.currentTarget, cur, [cur.status !== "stopped" ? ["Stop agent process", () => busy(null, () => api("POST", wsPath(cur.id, "/stop"), {}))] : null]);
    }}, "⋯"));
}
function renderState() {
  const c = S.cur;
  if (!c) return;
  const s = c.ws.status;
  const active = s === "running" || s === "creating" || s === "setup";
  $("#working").hidden = !active;
  $("#workingText").textContent = s === "running" ? "Working…" : (c.ws.status_detail || (s === "setup" ? "Running setup…" : "Creating the workspace…"));
  chatComposer.stop.hidden = !(s === "running" || s === "waiting");
  chatComposer.send.textContent = s === "running" || s === "waiting" ? "Queue" : "Send";
  chatComposer.ta.placeholder = s === "stopped" ? "Send a message to restart the agent…" : "Message the agent… (/ for commands)";
  $("#permBar").hidden = ![...c.perms.values()].some((p) => !p.done);
}
function renderQueued() {
  const c = S.cur;
  const q = c ? c.queued : [];
  $("#queued").hidden = !q.length;
  fill($("#queued"), q.map((t) => h("span", {class: "pill info", title: t}, "Queued: " + (t.length > 60 ? t.slice(0, 60) + "…" : t || "image"))));
}
// Permission mode, plus the agent's own session modes and config options.
let barKey = "";
function renderBar() {
  const c = S.cur;
  if (!c) return;
  const usage = c.usage && c.usage.size ? Math.round(100 * c.usage.used / c.usage.size) : null;
  const key = JSON.stringify([c.id, c.ws.permission_mode, c.modes, c.configOptions, usage]);
  if (key === barKey) return;
  barKey = key;
  const select = (label, current, options, onPick) => {
    const s = h("select", {class: "in sm", "aria-label": label, title: label});
    for (const o of options) {
      if (o.options) s.append(h("optgroup", {label: str(o.name || o.group)}, o.options.map((x) => option(x.value, str(x.name || x.value), x.value === current))));
      else s.append(option(o.value, str(o.name || o.value), o.value === current));
    }
    s.addEventListener("change", async () => {
      try { await onPick(s.value); } catch (e) { toast(e.message, true); barKey = ""; renderBar(); }
    });
    return s;
  };
  const nodes = [select("Permissions", c.ws.permission_mode || "ask", [{value: "ask", name: "Ask first"}, {value: "auto", name: "Auto-approve"}],
    async (v) => apply(await api("PATCH", wsPath(c.id), {permission_mode: v})))];
  const opts = Array.isArray(c.configOptions) ? c.configOptions : [];
  const modes = c.modes && c.modes.availableModes;
  if (modes && modes.length && !opts.some((o) => o.category === "mode" || o.id === "mode")) {
    nodes.push(select("Agent mode", c.modes.currentModeId, modes.map((m) => ({value: m.id, name: m.name})),
      (v) => api("POST", wsPath(c.id, "/mode"), {mode_id: v})));
  }
  for (const o of opts) {
    if (o.type === "boolean") {
      const box = h("input", {type: "checkbox", checked: !!o.currentValue});
      box.addEventListener("change", () => busy(box, () => api("POST", wsPath(c.id, "/option"), {config_id: o.id, value: box.checked})));
      nodes.push(h("label", {class: "check"}, box, str(o.name || o.id)));
    } else if (Array.isArray(o.options)) {
      nodes.push(select(str(o.name || o.id), o.currentValue, o.options, (v) => api("POST", wsPath(c.id, "/option"), {config_id: o.id, value: v})));
    }
  }
  if (usage != null) nodes.push(h("span", {class: "usage", title: c.usage.used + " of " + c.usage.size + " tokens of context"}, usage + "% context"));
  fill(chatComposer.extra, nodes);
}
function buildChatComposer() {
  chatComposer = composer({
    placeholder: "Message the agent…",
    commands: () => (S.cur ? S.cur.commands : []),
    onSend: async (text, images) => {
      const c = S.cur;
      const r = await api("POST", wsPath(c.id, "/prompt"), images.length ? {text, images} : {text});
      if (r.queued && S.cur === c) { c.queued.push(text); renderQueued(); }
      if (S.cur === c) toBottom();
    },
  });
  chatComposer.stop.addEventListener("click", () => busy(chatComposer.stop, async () => {
    const c = S.cur;
    await api("POST", wsPath(c.id, "/cancel"), {});
    c.queued = []; renderQueued();
  }));
  $("#composer").append(chatComposer.el);
}

// ---------------------------------------------------------------- right panel
function selectTab(tab) {
  const c = S.cur;
  if (!c) return;
  c.tab = tab;
  for (const b of document.querySelectorAll(".paneltabs [role=tab]")) b.setAttribute("aria-selected", String(b.dataset.tab === tab));
  for (const t of ["changes", "pull", "files", "shell"]) $("#tab-" + t).hidden = t !== tab;
  loadTab();
}
function loadTab(force) {
  const c = S.cur;
  if (!c || !c.tab || $("#panel").hidden) return;
  if (c.loadedTabs[c.tab] && !force) return;
  c.loadedTabs[c.tab] = true;
  ({changes: loadChanges, pull: loadPull, files: loadFiles, shell: buildShell})[c.tab](c);
}
// The tree probably changed: reload what is visible, mark the rest stale.
function changed(c) {
  if (!c.loaded) return;
  clearTimeout(c.diffTimer);
  c.diffTimer = setTimeout(() => {
    c.loadedTabs.changes = c.loadedTabs.pull = c.loadedTabs.files = false;
    loadTab();
    loadList().catch(() => {});
  }, 500);
}
const current = (c) => !c.closed && S.cur === c;
const refreshBar = (label, fn) => h("div", {class: "btnrow spread"}, h("span", {class: "sub ellip"}, label), h("button", {class: "btn sm", onclick: fn}, "Refresh"));

function buildChanges(c) {
  const msg = h("input", {class: "in", placeholder: "Commit message", "aria-label": "Commit message"});
  const commit = h("button", {class: "btn", type: "submit"}, "Commit");
  const push = h("button", {class: "btn", type: "button"}, "Push");
  const summary = h("div"), files = h("div"), pr = h("div", {class: "sect"});
  const title = h("input", {class: "in", required: true, maxlength: 250});
  const body = h("textarea", {class: "in"});
  const draft = h("input", {type: "checkbox"});
  const create = h("button", {class: "btn pri", type: "submit"}, "Create pull request");
  const prForm = h("form", {onsubmit: (e) => {
    e.preventDefault();
    busy(create, async () => {
      await api("POST", wsPath(c.id, "/pull"), {title: title.value.trim(), body: body.value, draft: draft.checked});
      toast("Pull request created");
      apply(await api("GET", wsPath(c.id)));
      c.loadedTabs.pull = false;
      if (current(c)) { await loadChanges(c); selectTab("pull"); }
    });
  }}, field("Title", title), field("Description", body), h("div", {class: "btnrow spread"}, h("label", {class: "check"}, draft, "Draft"), create));
  const gitDone = async (r) => {
    toast(r.detail || (r.ok ? "Done" : "Failed"), !r.ok);
    if (current(c)) await loadChanges(c);
    return r.ok;
  };
  const form = h("form", {class: "sect", onsubmit: (e) => {
    e.preventDefault();
    if (!msg.value.trim()) { msg.focus(); return; }
    busy(commit, async () => { if (await gitDone(await api("POST", wsPath(c.id, "/commit"), {message: msg.value.trim()}))) msg.value = ""; });
  }}, field("Commit", msg), h("div", {class: "btnrow"}, commit, push));
  push.addEventListener("click", () => busy(push, async () => gitDone(await api("POST", wsPath(c.id, "/push"), {}))));
  c.changes = {summary, files, form, pr, prForm, title, open: new Set()};
  fill($("#tab-changes"), summary, files, form, pr);
}
async function loadChanges(c) {
  if (!c.changes || !$("#tab-changes").firstChild) buildChanges(c);
  const v = c.changes;
  if (!v.summary.firstChild) fill(v.summary, h("div", {class: "empty"}, h("span", {class: "spin"})));
  let d;
  try { d = await api("GET", wsPath(c.id, "/diff")); }
  catch (e) {
    if (current(c)) { fill(v.summary, refreshBar("", () => loadChanges(c)), h("div", {class: "note warn"}, e.message)); fill(v.files); v.form.hidden = v.pr.hidden = true; }
    return;
  }
  if (!current(c)) return;
  const list = d.files || [], patches = parsePatch(d.patch);
  const adds = list.reduce((n, f) => n + (f.additions || 0), 0), dels = list.reduce((n, f) => n + (f.deletions || 0), 0);
  const repo = !!c.ws.repo;
  fill(v.summary,
    refreshBar(d.branch ? d.branch + (d.base ? " ← " + d.base : "") : "Scratch workspace", () => loadChanges(c)),
    h("div", {class: "btnrow summary"},
      h("span", {}, list.length + (list.length === 1 ? " file" : " files")),
      h("span", {class: "plus"}, "+" + adds), h("span", {class: "minus"}, "−" + dels),
      d.ahead ? h("span", {class: "pill"}, d.ahead + " commit" + (d.ahead === 1 ? "" : "s") + " ahead") : null,
      repo && d.ahead ? h("span", {class: "pill " + (d.pushed ? "ok" : "warn")}, d.pushed ? "Pushed" : "Not pushed") : null),
    d.truncated ? h("div", {class: "note warn"}, "The diff is too large and was cut off.") : null);
  fill(v.files, list.length ? list.map((f) => {
    const rows = patches.get(f.path);
    const slot = h("div");
    const det = h("details", {class: "file"},
      h("summary", {}, h("span", {class: "caret"}),
        h("span", {class: "st " + (f.status || ""), title: f.status}, ({added: "A", deleted: "D", renamed: "R", untracked: "U"})[f.status] || "M"),
        h("span", {class: "path"}, f.old_path && f.old_path !== f.path ? f.old_path + " → " + f.path : f.path),
        f.binary ? h("span", {class: "sub"}, "binary") : [h("span", {class: "plus"}, "+" + (f.additions || 0)), h("span", {class: "minus"}, "−" + (f.deletions || 0))]),
      slot);
    const draw = () => {
      if (det.open) v.open.add(f.path); else v.open.delete(f.path);
      if (!det.open || slot.firstChild) return;
      slot.append(rows && rows.some((r) => r[0] !== "meta") ? diffBox(rows)
        : h("div", {class: "none sub"}, f.binary ? "Binary file." : "No text diff to show."));
    };
    det.addEventListener("toggle", draw);
    if (v.open.has(f.path) || (list.length === 1 && rows && rows.length < 400)) { det.open = true; draw(); }
    return det;
  }) : h("div", {class: "empty"}, "No changes yet."));
  v.form.hidden = !repo;
  v.pr.hidden = !repo;
  if (c.ws.pull_url) {
    fill(v.pr, h("h3", {}, "Pull request"), extLink(c.ws.pull_url, "#" + (c.ws.pull_number || "") + " open on GitHub"), h("div", {class: "sub"}, "Push to update it."));
  } else if (d.ahead) {
    if (!v.title.value) v.title.value = c.ws.title || "";
    if (v.prForm.parentNode !== v.pr) fill(v.pr, h("h3", {}, "Open a pull request"), v.prForm);
    if (!d.pushed && !v.pr.querySelector(".note")) v.pr.insertBefore(h("div", {class: "note"}, "Push the branch first."), v.prForm);
    if (d.pushed && v.pr.querySelector(".note")) v.pr.querySelector(".note").remove();
  } else {
    fill(v.pr, h("h3", {}, "Pull request"), h("div", {class: "sub"}, "Commit and push changes to open one."));
  }
}
async function loadPull(c) {
  const box = $("#tab-pull");
  if (!c.ws.repo) { fill(box, h("div", {class: "empty"}, "This workspace has no repository.")); return; }
  if (!box.firstChild) fill(box, h("div", {class: "empty"}, h("span", {class: "spin"})));
  let d;
  try { d = await api("GET", wsPath(c.id, "/pull")); }
  catch (e) { if (current(c)) fill(box, refreshBar("", () => loadPull(c)), h("div", {class: "note bad"}, e.message)); return; }
  if (!current(c)) return;
  const p = d.pull;
  if (!p) {
    fill(box, refreshBar("", () => loadPull(c)), h("div", {class: "empty"}, h("p", {}, "No pull request yet."),
      h("button", {class: "btn", onclick: () => selectTab("changes")}, "Go to changes")));
    return;
  }
  const state = p.merged ? ["Merged", "pri"] : p.state === "closed" ? ["Closed", "bad"] : p.draft ? ["Draft", ""] : ["Open", "ok"];
  const autofix = h("input", {type: "checkbox", checked: !!c.ws.autofix});
  autofix.addEventListener("change", () => busy(autofix, async () => {
    try { apply(await api("PATCH", wsPath(c.id), {autofix: autofix.checked})); }
    catch (e) { autofix.checked = !autofix.checked; throw e; }
  }));
  const checkPill = (k) => {
    const r = k.conclusion || k.status || "pending";
    const cls = r === "success" ? "ok" : /fail|error|timed_out|action_required/.test(r) ? "bad" : /neutral|skipped|cancelled|stale/.test(r) ? "" : "warn";
    return h("span", {class: "pill " + cls}, r.replace(/_/g, " "));
  };
  const checks = d.checks || [], comments = d.comments || [];
  fill(box,
    refreshBar(str(p.head) + (p.base ? " → " + str(p.base) : ""), () => loadPull(c)),
    h("h3", {}, extLink(p.url, "#" + p.number), " " + str(p.title)),
    h("div", {class: "btnrow"}, h("span", {class: "pill " + state[1]}, state[0]),
      p.mergeable === false && !p.merged ? h("span", {class: "pill bad"}, "Merge conflicts") : null,
      p.mergeable === true && !p.merged && p.state !== "closed" ? h("span", {class: "pill ok"}, "No conflicts") : null),
    h("div", {class: "sect"}, h("label", {class: "check"}, autofix, "Autofix"),
      h("div", {class: "hint"}, "Let the agent respond to failing checks and review comments on this pull request.")),
    h("div", {class: "sect"}, h("h3", {}, "Checks (" + checks.length + ")"),
      checks.length ? checks.map((k) => h("div", {class: "listrow"}, h("span", {class: "grow"}, extLink(k.url, str(k.name))), checkPill(k))) : h("div", {class: "sub"}, "No checks reported.")),
    h("div", {class: "sect"}, h("h3", {}, "Comments (" + comments.length + ")"),
      comments.length ? comments.map((m) => h("div", {class: "comment"},
        h("header", {}, h("b", {}, str(m.author)),
          m.state ? h("span", {class: "pill " + (m.state === "APPROVED" ? "ok" : m.state === "CHANGES_REQUESTED" ? "warn" : "")}, str(m.state).toLowerCase().replace(/_/g, " ")) : null,
          m.path ? h("span", {class: "sub mono"}, m.path + (m.line ? ":" + m.line : "")) : null,
          h("span", {class: "sub"}, toDate(m.created_at) ? when(m.created_at) : ""), m.url ? extLink(m.url, "view", "sub") : null),
        m.body ? markdown(clip(str(m.body), 20000)) : null)) : h("div", {class: "sub"}, "No comments.")));
}
const size = (n) => n < 1024 ? n + " B" : n < 1048576 ? (n / 1024).toFixed(1) + " KB" : (n / 1048576).toFixed(1) + " MB";
function crumbs(c, path, isFile) {
  const parts = path ? path.split("/") : [];
  const go = (i) => { c.filesPath = parts.slice(0, i).join("/"); loadFiles(c); };
  return h("div", {class: "crumbs"}, h("button", {onclick: () => go(0)}, c.ws.repo ? c.ws.repo.split("/")[1] : "workspace"),
    parts.map((p, i) => ["/", isFile && i === parts.length - 1 ? h("span", {}, p) : h("button", {onclick: () => go(i + 1)}, p)]));
}
async function loadFiles(c) {
  const box = $("#tab-files"), path = c.filesPath, n = c.filesSeq = (c.filesSeq || 0) + 1;
  let d;
  try { d = await api("GET", wsPath(c.id, "/files?path=" + encodeURIComponent(path))); }
  catch (e) { if (current(c) && n === c.filesSeq) fill(box, crumbs(c, path), h("div", {class: "note warn"}, e.message), h("button", {class: "btn sm", onclick: () => loadFiles(c)}, "Retry")); return; }
  if (!current(c) || n !== c.filesSeq) return;
  const entries = (d.entries || []).slice().sort((a, b) => (b.dir - a.dir) || a.name.localeCompare(b.name));
  const join = (name) => path ? path + "/" + name : name;
  fill(box, crumbs(c, path), entries.length ? entries.map((e) => h("button", {class: "listrow", onclick: () => {
    if (e.dir) { c.filesPath = join(e.name); loadFiles(c); } else openFile(c, join(e.name));
  }}, h("span", {"aria-hidden": "true"}, e.dir ? "📁" : "📄"), h("span", {class: "grow"}, e.name + (e.dir ? "/" : "")), e.dir ? null : h("span", {class: "sub"}, size(e.size || 0))))
    : h("div", {class: "empty"}, "Empty directory."));
}
async function openFile(c, path) {
  const box = $("#tab-files"), n = c.filesSeq = (c.filesSeq || 0) + 1;
  let d;
  try { d = await api("GET", wsPath(c.id, "/file?path=" + encodeURIComponent(path))); }
  catch (e) { toast(e.message, true); return; }
  if (!current(c) || n !== c.filesSeq) return;
  let body;
  if (d.binary) body = h("div", {class: "empty"}, "Binary file (" + size(d.size || 0) + ").");
  else {
    const all = str(d.content).replace(/\n$/, "").split("\n"), lines = all.slice(0, 5000);
    body = [
      d.truncated || all.length > lines.length ? h("div", {class: "note warn"}, "Only the first part of this file is shown.") : null,
      h("div", {class: "viewer"}, h("pre", {class: "nums", "aria-hidden": "true"}, lines.map((_, i) => i + 1).join("\n")), h("pre", {}, lines.join("\n"))),
    ];
  }
  fill(box, crumbs(c, path, true), body);
  box.scrollTop = 0;
}
function buildShell(c) {
  const out = h("div", {class: "shellout", role: "log", "aria-live": "polite"});
  const input = h("input", {class: "in mono", placeholder: "Run a command…", "aria-label": "Command", autocomplete: "off", autocapitalize: "off", spellcheck: "false"});
  const run = h("button", {class: "btn pri", type: "submit"}, "Run");
  let pos = c.shell.length;
  const draw = () => {
    fill(out, c.shell.length ? c.shell.map((e) => [
      h("div", {class: "cmdl"}, "$ " + e.cmd),
      h("pre", {}, e.done ? e.output : "running…",
        e.done && e.truncated ? h("span", {class: "muted"}, "\n(output truncated)") : null,
        e.done && e.code ? h("span", {class: "exit"}, "\nexit " + e.code) : null)])
      : h("div", {class: "muted"}, "Commands run inside the workspace sandbox, at the repository root."));
    out.scrollTop = out.scrollHeight;
  };
  input.addEventListener("keydown", (ev) => {
    if (ev.key !== "ArrowUp" && ev.key !== "ArrowDown") return;
    ev.preventDefault();
    pos = Math.max(0, Math.min(c.shell.length, pos + (ev.key === "ArrowUp" ? -1 : 1)));
    input.value = c.shell[pos] ? c.shell[pos].cmd : "";
  });
  const form = h("form", {class: "inline", onsubmit: async (ev) => {
    ev.preventDefault();
    const cmd = input.value.trim();
    if (!cmd || c.shellBusy) return;
    const entry = {cmd, output: "", done: false};
    c.shell.push(entry); pos = c.shell.length; input.value = ""; c.shellBusy = true; run.disabled = true; draw();
    try {
      const r = await api("POST", wsPath(c.id, "/exec"), {command: cmd});
      Object.assign(entry, {output: clip(stripAnsi(str(r.output)), 100000), code: r.exit_code, truncated: r.truncated});
    } catch (e) { Object.assign(entry, {output: e.message, code: -1}); }
    entry.done = true; c.shellBusy = false; run.disabled = false;
    if (current(c)) { draw(); c.loadedTabs.changes = c.loadedTabs.files = false; }
  }}, input, run);
  fill($("#tab-shell"), out, form);
  draw();
}

// ---------------------------------------------------------------- routing, boot
function route() {
  closePopup();
  for (const d of document.querySelectorAll("dialog[open]")) d.close();
  setSide(false);
  const m = /^#\/s\/([^/?]+)/.exec(location.hash);
  let id = null;
  if (m) try { id = decodeURIComponent(m[1]); } catch (_) {}
  if (id) { openChat(id); return; }
  closeChat();
  setPanel(false, false);
  delete $("#topActs").dataset.key;
  document.title = "Workspaces · sub2agent";
  renderList();
  showNew();
}
async function boot() {
  try {
    S.me = await api("GET", "/me");
    S.config = await api("GET", "/workspaces/config");
  } catch (e) {
    $("#boot").textContent = e.message;
    return;
  }
  $("#boot").remove();
  $("#app").hidden = false;
  $("#whoami").textContent = S.me.name || S.me.email || "";
  $("#sideOpen").addEventListener("click", () => setSide(true));
  $("#sideClose").addEventListener("click", () => setSide(false));
  if (!S.config.enabled) {
    show("offView");
    $("#pageTitle").textContent = "Workspaces";
    $("#offReason").textContent = S.config.reason || "The administrator has not enabled them on this server.";
    for (const s of ["#newBtn", "#ghBtn", "#envBtn", "#schedBtn", "#archToggle"]) $(s).hidden = true;
    $("#archToggle").parentElement.hidden = true;
    return;
  }
  $("#ghBtn").addEventListener("click", () => { setSide(false); githubDialog(); });
  $("#envBtn").addEventListener("click", () => { setSide(false); envDialog(); });
  $("#schedBtn").addEventListener("click", () => { setSide(false); scheduleDialog(); });
  $("#newBtn").addEventListener("click", () => setSide(false));
  $("#archToggle").addEventListener("change", (e) => { S.archived = e.target.checked; loadList().catch((x) => toast(x.message, true)); });
  $("#backdrop").addEventListener("click", () => { setSide(false); if (matchMedia("(max-width:1150px)").matches) setPanel(false, false); });
  $("#panelClose").addEventListener("click", () => setPanel(false));
  for (const b of document.querySelectorAll(".paneltabs [role=tab]")) b.addEventListener("click", () => selectTab(b.dataset.tab));
  $("#earlier").addEventListener("click", showEarlier);
  $("#jump").addEventListener("click", () => { toBottom(); $("#jump").hidden = true; });
  $("#timeline").addEventListener("scroll", () => { if (nearBottom()) $("#jump").hidden = true; }, {passive: true});
  $("#permJump").addEventListener("click", () => {
    const p = S.cur && [...S.cur.perms.values()].find((x) => !x.done);
    if (!p) return;
    while (!p.el.isConnected && S.cur.hidden.length) showEarlier();
    p.el.scrollIntoView({block: "center"});
  });
  // keep the newest message in view when the composer or window changes size
  let stick = true;
  $("#timeline").addEventListener("scroll", () => { stick = nearBottom(); }, {passive: true});
  new ResizeObserver(() => { if (stick && S.cur) toBottom(); }).observe($("#timeline"));
  addEventListener("resize", backdrop);
  buildChatComposer();

  await Promise.all([
    loadGitHub(),
    loadEnvs().catch((e) => toast(e.message, true)),
    loadList().catch((e) => toast(e.message, true)),
  ]);
  addEventListener("hashchange", route);
  route();

  // statuses of the other sessions, and of the pull request in view
  let ticks = 0;
  setInterval(() => {
    if (document.hidden) return;
    loadList().catch(() => {});
    const c = S.cur;
    if (++ticks % 6 === 0 && c && c.tab === "pull" && !$("#panel").hidden) loadPull(c);
  }, 5000);
}
boot();

})();
