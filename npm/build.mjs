#!/usr/bin/env node
// Lays out the npm packages of one release from the client binaries that
// `make clients` built (bin/clients/sub2agent-OS-ARCH[.exe]):
//
//   node npm/build.mjs --version 0.1.0 --clients bin/clients --out dist/npm
//
// dist/npm/<dir> then holds, ready for `npm publish`: one package per
// platform (@sub2agent/linux-x64, ...), the sub2agent package that depends
// on them, and the sub2agent-cli alias. All carry the same version, and the
// binaries are the very files the GitHub Release attaches.

import { copyFileSync, chmodSync, cpSync, existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, "..");

// Go GOOS/GOARCH -> npm process.platform/process.arch.
export const PLATFORMS = [
  { goos: "darwin", goarch: "arm64", os: "darwin", cpu: "arm64" },
  { goos: "darwin", goarch: "amd64", os: "darwin", cpu: "x64" },
  { goos: "linux", goarch: "arm64", os: "linux", cpu: "arm64" },
  { goos: "linux", goarch: "amd64", os: "linux", cpu: "x64" },
  { goos: "windows", goarch: "arm64", os: "win32", cpu: "arm64" },
  { goos: "windows", goarch: "amd64", os: "win32", cpu: "x64" },
];

const { values } = parseArgs({
  options: {
    version: { type: "string" },
    clients: { type: "string", default: join(root, "bin", "clients") },
    out: { type: "string", default: join(root, "dist", "npm") },
  },
});
const version = values.version;
if (!version || !/^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/.test(version)) {
  console.error("build.mjs: --version X.Y.Z[-pre] is required");
  process.exit(2);
}

const readJSON = (f) => JSON.parse(readFileSync(f, "utf8"));
const writeJSON = (f, v) => writeFileSync(f, JSON.stringify(v, null, 2) + "\n");
const base = readJSON(join(here, "sub2agent", "package.json"));

rmSync(values.out, { recursive: true, force: true });
mkdirSync(values.out, { recursive: true });

const optional = {};
for (const p of PLATFORMS) {
  const name = `@sub2agent/${p.os}-${p.cpu}`;
  const exe = p.goos === "windows" ? "sub2agent.exe" : "sub2agent";
  const src = join(values.clients, `sub2agent-${p.goos}-${p.goarch}${p.goos === "windows" ? ".exe" : ""}`);
  if (!existsSync(src)) {
    console.error(`build.mjs: missing ${src} (run make clients)`);
    process.exit(1);
  }
  const dir = join(values.out, `${p.os}-${p.cpu}`);
  mkdirSync(join(dir, "bin"), { recursive: true });
  copyFileSync(src, join(dir, "bin", exe));
  chmodSync(join(dir, "bin", exe), 0o755);
  writeJSON(join(dir, "package.json"), {
    name,
    version,
    description: `The sub2agent client for ${p.os} ${p.cpu}: install sub2agent, not this package`,
    license: base.license,
    homepage: base.homepage,
    repository: { ...base.repository, directory: "npm" },
    os: [p.os],
    cpu: [p.cpu],
    files: ["bin"],
    preferUnplugged: true,
  });
  copyFileSync(join(root, "LICENSE"), join(dir, "LICENSE"));
  writeFileSync(join(dir, "README.md"), `# ${name}\n\nThe native sub2agent client for ${p.os} ${p.cpu}. Install [\`sub2agent\`](https://www.npmjs.com/package/sub2agent) instead; it picks this package for you.\n`);
  optional[name] = version;
}

const main = join(values.out, "sub2agent");
cpSync(join(here, "sub2agent"), main, { recursive: true });
copyFileSync(join(root, "README.md"), join(main, "README.md"));
copyFileSync(join(root, "LICENSE"), join(main, "LICENSE"));
writeJSON(join(main, "package.json"), { ...base, version, optionalDependencies: optional });

const alias = join(values.out, "sub2agent-cli");
cpSync(join(here, "sub2agent-cli"), alias, { recursive: true });
const aliasPkg = readJSON(join(here, "sub2agent-cli", "package.json"));
writeJSON(join(alias, "package.json"), { ...aliasPkg, version, dependencies: { sub2agent: version } });
copyFileSync(join(root, "LICENSE"), join(alias, "LICENSE"));

// Publish order: platforms first, so the main package never points at a
// version npm does not have yet; the alias last.
writeFileSync(
  join(values.out, "publish-order.txt"),
  [...PLATFORMS.map((p) => `${p.os}-${p.cpu}`), "sub2agent", "sub2agent-cli"].join("\n") + "\n",
);
console.log(`npm packages for ${version} in ${values.out}`);
