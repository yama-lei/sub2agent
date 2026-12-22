// Runs the real launcher against a stand-in native binary (a shell script
// laid out where @sub2agent/<platform> would put sub2agent) and checks what
// a user's terminal and process supervisor see.
//
//   node --test npm/test/
import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { cpSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const unix = process.platform !== "win32";

test("both npm packages include the entry points declared in their manifests", () => {
  for (const name of ["sub2agent", "sub2agent-cli"]) {
    const dir = join(here, "..", name);
    const { bin } = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"));
    for (const command of ["sub", "sub2agent"]) {
      assert.ok(bin[command], `${name} must declare ${command}`);
      assert.match(readFileSync(join(dir, bin[command]), "utf8"), /^#!\/usr\/bin\/env node\r?\n/);
    }
  }
});

// The stand-in: records its argv and SUB2AGENT_PROG, reports signals it gets.
const STUB = `#!/bin/sh
echo "prog=$SUB2AGENT_PROG args=$*" > "$STUB_LOG"
case "$1" in
  exit) exit "$2" ;;
  selfkill) kill -"$2" $$ ;;
  wait)
    trap 'echo got-TERM >> "$STUB_LOG"; exit 42' TERM
    trap 'echo got-INT >> "$STUB_LOG"' INT
    echo ready >> "$STUB_LOG"
    while :; do
      sleep 5 &
      wait $!
    done ;;
esac
`;

function install() {
  const dir = mkdtempSync(join(tmpdir(), "sub2agent-launch-"));
  const nm = join(dir, "node_modules");
  cpSync(join(here, "..", "sub2agent"), join(nm, "sub2agent"), { recursive: true });
  const bin = join(nm, "@sub2agent", `${process.platform}-${process.arch}`, "bin");
  mkdirSync(bin, { recursive: true });
  writeFileSync(join(bin, "sub2agent"), STUB, { mode: 0o644 }); // mode lost on purpose
  return { dir, launcher: join(nm, "sub2agent", "bin", "sub.js"), log: join(dir, "stub.log") };
}

function run(t, args) {
  const child = spawn(process.execPath, [t.launcher, ...args], {
    env: { ...process.env, STUB_LOG: t.log },
    stdio: "ignore",
  });
  const done = new Promise((resolve) => child.on("exit", (code, signal) => resolve({ code, signal })));
  return { child, done };
}

async function waitFor(file, text) {
  for (let i = 0; i < 200; i++) {
    try {
      if (readFileSync(file, "utf8").includes(text)) return;
    } catch {}
    await new Promise((r) => setTimeout(r, 25));
  }
  throw new Error(`timed out waiting for ${text} in ${file}`);
}

test("passes args, the command name and the exit status through", { skip: !unix }, async () => {
  const t = install();
  const { done } = run(t, ["exit", "7"]);
  assert.deepEqual(await done, { code: 7, signal: null });
  assert.match(readFileSync(t.log, "utf8"), /^prog=sub args=exit 7$/m);
});

test("dies by the same signal as the binary", { skip: !unix }, async () => {
  const t = install();
  const { done } = run(t, ["selfkill", "TERM"]);
  assert.deepEqual(await done, { code: null, signal: "SIGTERM" });
});

test("forwards SIGTERM to the binary and returns its status", { skip: !unix }, async () => {
  const t = install();
  const { child, done } = run(t, ["wait"]);
  await waitFor(t.log, "ready");
  child.kill("SIGTERM");
  assert.deepEqual(await done, { code: 42, signal: null });
  assert.match(readFileSync(t.log, "utf8"), /got-TERM/);
});

test("survives SIGINT so the binary decides what Ctrl-C does", { skip: !unix }, async () => {
  const t = install();
  const { child, done } = run(t, ["wait"]);
  await waitFor(t.log, "ready");
  child.kill("SIGINT"); // the launcher alone: a TTY would signal both
  await new Promise((r) => setTimeout(r, 200));
  assert.equal(child.exitCode, null, "launcher exited on SIGINT");
  child.kill("SIGTERM");
  assert.deepEqual(await done, { code: 42, signal: null });
});

test("explains a missing platform package", async () => {
  const dir = mkdtempSync(join(tmpdir(), "sub2agent-launch-"));
  cpSync(join(here, "..", "sub2agent"), join(dir, "node_modules", "sub2agent"), { recursive: true });
  const child = spawn(process.execPath, [join(dir, "node_modules", "sub2agent", "bin", "sub.js")], { stdio: ["ignore", "ignore", "pipe"] });
  let err = "";
  child.stderr.on("data", (d) => (err += d));
  const code = await new Promise((r) => child.on("exit", r));
  assert.equal(code, 1);
  assert.match(err, /is not installed.*npm i -g sub2agent/s);
});

// A stale optional platform package can remain hoisted after an upgrade.
// Starting a different Local Host version than the one installed is unsafe.
test("an upgrade refuses a stale platform package", { skip: !unix }, async () => {
  const t = install();
  const pkg = `@sub2agent/${process.platform}-${process.arch}`;
  const modules = join(t.dir, "node_modules");
  const entry = join(modules, "sub2agent", "package.json");
  const main = JSON.parse(readFileSync(entry, "utf8"));
  main.version = "0.2.0-rc.1";
  main.optionalDependencies[pkg] = main.version;
  writeFileSync(entry, JSON.stringify(main));
  writeFileSync(join(modules, pkg, "package.json"), JSON.stringify({ name: pkg, version: "0.1.0" }));
  const child = spawn(process.execPath, [t.launcher, "--version"], {
    stdio: ["ignore", "ignore", "pipe"], env: { ...process.env, STUB_LOG: t.log },
  });
  let error = "";
  child.stderr.on("data", (chunk) => (error += chunk));
  assert.equal(await new Promise((resolve) => child.on("exit", resolve)), 1);
  assert.match(error, /0\.1\.0.*0\.2\.0-rc\.1.*npm i -g sub2agent/);
  assert.throws(() => readFileSync(t.log), { code: "ENOENT" });
});
