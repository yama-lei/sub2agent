// Passive Bun.FetchSession stream & rate-limit header tap for Claude Code
// (pattern adapted from yetone/magpie, MIT License).
// Never modifies requests, headers, connections, or TLS; only records SSE usage
// and rate-limit response headers to SUB2AGENT_TAP_FILE for accounting/failover.
(() => {
  const file = process.env.SUB2AGENT_TAP_FILE;
  delete process.env.SUB2AGENT_TAP_FILE;
  if (!file) return;

  const ours = /(^|\s)--preload(=|\s+)\S*sub2agent-tap-\S*/;
  const opts = (process.env.BUN_OPTIONS || "").replace(ours, "").trim();
  if (opts) process.env.BUN_OPTIONS = opts;
  else delete process.env.BUN_OPTIONS;
  const argv = process.execArgv;
  for (let i = argv.length - 1; i >= 0; i--) {
    if (!/sub2agent-tap-/.test(argv[i])) continue;
    if (argv[i].startsWith("--preload=")) argv.splice(i, 1);
    else if (argv[i - 1] === "--preload") argv.splice(--i, 2);
  }

  const fs = require("fs");
  let fd;
  try { fd = fs.openSync(file, "a"); } catch { return; }
  const put = (obj) => {
    try { fs.writeSync(fd, JSON.stringify(obj) + "\n"); } catch {}
  };

  const Real = globalThis.Bun && Bun.FetchSession;
  if (typeof Real !== "function") return;

  Bun.FetchSession = function (...args) {
    const sess = new Real(...args);
    const origFetch = sess.fetch.bind(sess);
    sess.fetch = async (input, init) => {
      const resp = await origFetch(input, init);
      try {
        const url = typeof input === "string" ? input : (input && input.url) || "";
        if (url.includes("/v1/messages")) {
          const limits = {};
          resp.headers.forEach((v, k) => {
            if (k.startsWith("anthropic-ratelimit-") || k === "retry-after") limits[k] = v;
          });
          if (resp.status === 429 || Object.keys(limits).length > 0) {
            put({ kind: "headers", status: resp.status, limits });
          }
          if (resp.ok && resp.body && typeof resp.clone === "function") {
            const copy = resp.clone();
            (async () => {
              try {
                const reader = copy.body.getReader();
                const dec = new TextDecoder();
                let buf = "";
                for (;;) {
                  const { done, value } = await reader.read();
                  if (done) break;
                  buf += dec.decode(value, { stream: true });
                  let idx;
                  while ((idx = buf.indexOf("\n")) >= 0) {
                    const line = buf.slice(0, idx).trim();
                    buf = buf.slice(idx + 1);
                    if (!line.startsWith("data:")) continue;
                    const data = line.slice(5).trim();
                    if (!data || data === "[DONE]") continue;
                    try {
                      const ev = JSON.parse(data);
                      if (ev.type === "message_start" && ev.message && ev.message.usage) {
                        put({ kind: "usage", model: ev.message.model || "", usage: ev.message.usage });
                      } else if (ev.type === "message_delta" && ev.usage) {
                        put({ kind: "usage", usage: ev.usage });
                      }
                    } catch {}
                  }
                }
              } catch {}
            })();
          }
        }
      } catch {}
      return resp;
    };
    return sess;
  };
})();
