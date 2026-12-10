// Builds the real npm packages from stand-in client binaries, packs them
// with the real npm, and drives scripts/npm-publish.sh against a recording
// stand-in for npm, the way the release workflow and a first manual
// publish run it.
//
//   node --test npm/test/
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, "..", "..");
const unix = process.platform !== "win32";

function buildPackages(version) {
  const tmp = mkdtempSync(join(tmpdir(), "s2a-npm-"));
  const clients = join(tmp, "clients");
  mkdirSync(clients);
  for (const [goos, goarch] of [
    ["darwin", "arm64"], ["darwin", "amd64"], ["linux", "arm64"],
    ["linux", "amd64"], ["windows", "arm64"], ["windows", "amd64"],
  ]) {
    const ext = goos === "windows" ? ".exe" : "";
    writeFileSync(join(clients, `sub2agent-${goos}-${goarch}${ext}`), "stub\n");
  }
  const out = join(tmp, "npm");
  execFileSync(process.execPath, [join(root, "npm", "build.mjs"), "--version", version, "--clients", clients, "--out", out]);
  const dirs = readFileSync(join(out, "publish-order.txt"), "utf8").trim().split("\n");
  return { tmp, out, dirs };
}

// The repository is MIT; a package that says UNLICENSED tells npm users it
// is proprietary, and one without LICENSE does not carry the notice MIT
// requires.
test("TestNpmPackagesAreMITAndShipTheLicense", () => {
  const { out, dirs } = buildPackages("0.1.0");
  for (const dir of dirs) {
    const pkg = JSON.parse(readFileSync(join(out, dir, "package.json"), "utf8"));
    assert.equal(pkg.license, "MIT", `${pkg.name} license`);
    const [packed] = JSON.parse(execFileSync("npm", ["pack", "--dry-run", "--json"], {
      cwd: join(out, dir), encoding: "utf8", shell: !unix,
    }));
    const files = packed.files.map((f) => f.path);
    assert.ok(files.includes("LICENSE"), `${pkg.name} packs ${files.join(", ")}`);
  }
});

// A stand-in npm: `npm view NAME@V` succeeds only for names listed in
// $PUBLISHED; every `npm publish` is recorded with its cwd and args.
const FAKE_NPM = `#!/bin/sh
case "$1" in
  view) grep -qxF "$2" "$PUBLISHED" && { echo "\${2##*@}"; exit 0; }; exit 1 ;;
  publish) read -r answer || answer=none; echo "$(basename "$PWD") $* <$answer" >> "$NPM_LOG"; exit 0 ;;
esac
exit 3
`;

function runPublish(env, ...args) {
  const { tmp, out } = buildPackages("0.2.0");
  const bin = join(tmp, "bin");
  mkdirSync(bin);
  writeFileSync(join(bin, "npm"), FAKE_NPM);
  chmodSync(join(bin, "npm"), 0o755);
  const log = join(tmp, "npm.log");
  writeFileSync(log, "");
  const published = join(tmp, "published");
  writeFileSync(published, (env.PUBLISHED || []).join("\n") + "\n");
  execFileSync(join(root, "scripts", "npm-publish.sh"), [out, ...args], {
    env: {
      PATH: `${bin}:${process.env.PATH}`, NPM_LOG: log, PUBLISHED: published,
      ...(env.GITHUB_ACTIONS ? { GITHUB_ACTIONS: "true" } : {}),
    },
    encoding: "utf8",
    input: env.input,
  });
  return readFileSync(log, "utf8").trim().split("\n").filter(Boolean);
}

// The first release cannot go through trusted publishing (npm only trusts a
// workflow for a package that exists), so the same script must also publish
// from a maintainer's machine, where npm refuses --provenance.
test("TestFirstNpmPublishRunsFromAMaintainerMachine", { skip: !unix }, () => {
  const calls = runPublish({});
  assert.deepEqual(calls.map((c) => c.split(" ")[0]), [
    "darwin-arm64", "darwin-x64", "linux-arm64", "linux-x64", "win32-arm64", "win32-x64",
    "sub2agent", "sub2agent-cli",
  ]);
  for (const c of calls) {
    assert.match(c, / publish --access public --tag latest </);
  }
});

test("TestNpmPublishInActionsAddsProvenanceAndSkipsPublished", { skip: !unix }, () => {
  const calls = runPublish(
    { GITHUB_ACTIONS: true, PUBLISHED: ["@sub2agent/darwin-arm64@0.2.0", "@sub2agent/darwin-x64@0.2.0"] },
    "next",
  );
  assert.equal(calls.length, 6);
  assert.equal(calls[0].split(" ")[0], "linux-arm64");
  for (const c of calls) {
    assert.match(c, / publish --access public --tag next --provenance </);
  }
});

// npm asks the maintainer for a one-time password on its stdin. The loop
// once fed publish-order.txt to stdin, so npm read a package name instead,
// failed with EOTP, and the loop skipped the package that was swallowed.
test("TestNpmPublishLeavesStdinToTheMaintainer", { skip: !unix }, () => {
  const answers = Array.from({ length: 8 }, (_, i) => `otp${i}`);
  const calls = runPublish({ input: answers.join("\n") + "\n" });
  assert.equal(calls.length, 8);
  calls.forEach((c, i) => assert.ok(c.endsWith(`<otp${i}`), c));
});
