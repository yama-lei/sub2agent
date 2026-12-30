import assert from "node:assert/strict";
import test from "node:test";
import { agent, count, money, parse, part, readAt, resets, total } from "./format.js";

test("agents have Herdr's own icons and a private one has none", () => {
  assert.equal(agent("agy").icon, "icons/antigravity.svg");
  assert.deepEqual(agent("mine"), { icon: "icons/agent.svg", name: "mine", tint: true });
  assert.equal(agent("constructor").name, "constructor");
});

test("numbers", () => {
  assert.deepEqual([0, 0.001, 5.064].map(money), ["$0.00", "<$0.01", "$5.06"]);
  assert.deepEqual([12, 4158221, 547147].map(count), ["12", "4.2M", "547K"]);
  assert.deepEqual([part(5, 0), part(9, 3), part(1, 4)], [0, 1, 0.25]);
  const day = { turns: 2, input_tokens: 1, output_tokens: 2, cache_read: 3, cache_create: 4, cost_usd: 0.5 };
  assert.deepEqual(total([day, day]), { turns: 4, tokens: 20, cost: 1 });
});

test("times", () => {
  assert.equal(resets(0, 100), "");
  assert.equal(resets(50, 100), "reset since this reading");
  assert.equal(resets(100 + 3 * 86400 + 7200, 100), "resets in 3d 2h");
  assert.equal(readAt(0, 100), "never read");
  assert.equal(readAt(100, 100 + 5400), "read 1h 30m ago");
});

test("only a whole answer is data", () => {
  assert.equal(parse({ code: 0, stdout: '{"signed_in":false}', stderr: "" }).signed_in, false);
  assert.throws(() => parse({ code: 1, stdout: "", stderr: "bad config\nmore" }), /^Error: bad config$/);
  assert.throws(() => parse({ code: 0, stdout: "null", stderr: "" }), /no answer/);
});
