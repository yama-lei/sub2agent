"use strict";
// Runs the native sub2agent client from the @sub2agent/<platform> package
// npm installed beside this one (optionalDependencies + os/cpu fields).
//
// The child shares the terminal: Ctrl-C reaches it from the TTY, so this
// process only waits, mirrors its exit status, and forwards signals that do
// not come from the terminal (kill, systemd, a closing SSH session).

const { spawn } = require("child_process");
const fs = require("fs");
const path = require("path");

const PLATFORMS = {
  "darwin-arm64": "@sub2agent/darwin-arm64",
  "darwin-x64": "@sub2agent/darwin-x64",
  "linux-arm64": "@sub2agent/linux-arm64",
  "linux-x64": "@sub2agent/linux-x64",
  "win32-arm64": "@sub2agent/win32-arm64",
  "win32-x64": "@sub2agent/win32-x64",
};

function binaryPath() {
  const key = `${process.platform}-${process.arch}`;
  const pkg = PLATFORMS[key];
  if (!pkg) {
    throw new Error(`sub2agent has no build for ${key}. Supported: ${Object.keys(PLATFORMS).join(", ")}`);
  }
  const exe = process.platform === "win32" ? "sub2agent.exe" : "sub2agent";
  let file;
  try {
    file = require.resolve(`${pkg}/bin/${exe}`);
  } catch {
    throw new Error(
      `${pkg} is not installed. npm skips optional dependencies with --omit=optional ` +
        `or when the lockfile came from another platform; reinstall with: npm i -g sub2agent`,
    );
  }
  if (process.platform !== "win32") {
    try {
      fs.accessSync(file, fs.constants.X_OK);
    } catch {
      fs.chmodSync(file, 0o755); // some package managers drop the mode bits
    }
  }
  return file;
}

module.exports = function launch(prog) {
  let file;
  try {
    file = binaryPath();
  } catch (err) {
    process.stderr.write(`${prog}: ${err.message}\n`);
    process.exit(1);
  }

  const child = spawn(file, process.argv.slice(2), {
    stdio: "inherit",
    env: { ...process.env, SUB2AGENT_PROG: prog },
    windowsHide: false,
  });

  // The terminal sends SIGINT/SIGQUIT to the whole foreground group, child
  // included: ignore them here so the child decides. Forward the rest.
  const ignore = () => {};
  process.on("SIGINT", ignore);
  process.on("SIGQUIT", ignore);
  const forwarded = ["SIGTERM", "SIGHUP"];
  const forward = (sig) => () => {
    if (child.exitCode === null && child.signalCode === null) child.kill(sig);
  };
  const handlers = forwarded.map((sig) => [sig, forward(sig)]);
  for (const [sig, h] of handlers) {
    if (process.platform !== "win32" || sig !== "SIGHUP") process.on(sig, h);
  }

  child.on("error", (err) => {
    process.stderr.write(`${prog}: cannot run ${file}: ${err.message}\n`);
    process.exit(1);
  });
  child.on("exit", (code, signal) => {
    if (signal) {
      // Die the same way, so a shell sees 128+n and a parent sees the signal.
      for (const [sig, h] of handlers) process.removeListener(sig, h);
      process.removeListener("SIGINT", ignore);
      process.removeListener("SIGQUIT", ignore);
      process.kill(process.pid, signal);
      return;
    }
    process.exit(code === null ? 1 : code);
  });
};

module.exports.binaryPath = binaryPath;
