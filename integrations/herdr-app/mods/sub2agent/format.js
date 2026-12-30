// The page's words and numbers, apart from the drawing so that Node can test them.

const AGENTS = {
  claude: ["claude", "Claude Code", false],
  codex: ["codex", "Codex", false],
  agy: ["antigravity", "Antigravity", false],
  omp: ["omp", "oh-my-pi", true],
  pi: ["pi", "Pi", true],
  gemini: ["gemini", "Gemini", true],
  opencode: ["opencode", "OpenCode", true],
};

/** An agent's name and the icon Herdr ships for it; `tint`: drawn in the text color. */
export function agent(id) {
  const [icon, name, tint] = Object.hasOwn(AGENTS, id) ? AGENTS[id] : ["agent", id, true];
  return { icon: `icons/${icon}.svg`, name, tint };
}

export function money(usd) {
  const v = Number(usd) || 0;
  return v > 0 && v < 0.01 ? "<$0.01" : `$${v.toFixed(2)}`;
}

export function count(n) {
  const v = Number(n) || 0;
  for (const [size, unit] of [[1e9, "B"], [1e6, "M"], [1e3, "K"]]) {
    if (v >= size) return `${(v / size).toFixed(v >= 100 * size ? 0 : 1)}${unit}`;
  }
  return String(v);
}

export const tokens = (u) => u.input_tokens + u.output_tokens + u.cache_read + u.cache_create;

export function total(days) {
  const sum = { turns: 0, tokens: 0, cost: 0 };
  for (const d of days) {
    sum.turns += d.turns;
    sum.tokens += tokens(d);
    sum.cost += d.cost_usd;
  }
  return sum;
}

/** A share for a bar, 0 to 1. */
export const part = (value, of) => (of > 0 ? Math.min(1, Math.max(0, value / of)) : 0);

function span(seconds) {
  const m = Math.max(1, Math.round(seconds / 60));
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  return h % 24 ? `${Math.floor(h / 24)}d ${h % 24}h` : `${Math.floor(h / 24)}d`;
}

export function resets(at, now) {
  if (!at) return "";
  return at <= now ? "reset since this reading" : `resets in ${span(at - now)}`;
}

export function readAt(at, now) {
  if (!at) return "never read";
  return now - at < 60 ? "read just now" : `read ${span(now - at)} ago`;
}

/** What `sub account` said, or an Error to show. */
export function parse(result) {
  let data = null;
  if (result.code === 0) {
    try { data = JSON.parse(result.stdout); } catch { /* said below */ }
  }
  if (data && typeof data.signed_in === "boolean") return data;
  const said = String(result.stderr ?? "").trim().split("\n")[0];
  throw new Error(said || "sub gave no answer this page understands");
}
