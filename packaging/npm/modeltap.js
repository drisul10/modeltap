#!/usr/bin/env node
// Starts the modeltap program of this system. npm installs it as an optional package.
"use strict";

const { spawn } = require("node:child_process");
const path = require("node:path");

const name = `@andrisul/modeltap-${process.platform}-${process.arch}`;
let program;
try {
  const dir = path.dirname(require.resolve(`${name}/package.json`));
  program = path.join(dir, "bin", process.platform === "win32" ? "modeltap.exe" : "modeltap");
} catch {
  console.error(
    `modeltap: the package ${name} is missing. Either modeltap has no build for this system, or npm left out ` +
      "the optional packages. Run `npm install -g modeltap --include=optional`.",
  );
  process.exit(1);
}

const child = spawn(program, process.argv.slice(2), { stdio: "inherit" });
// Ctrl-C reaches the program from the terminal. The other signals come only to this process.
process.on("SIGINT", () => {});
for (const signal of ["SIGTERM", "SIGHUP"]) process.on(signal, () => child.kill(signal));
child.on("error", (err) => {
  console.error(`modeltap: ${err.message}`);
  process.exit(1);
});
child.on("exit", (code, signal) => {
  if (!signal) process.exit(code);
  for (const s of ["SIGINT", "SIGTERM", "SIGHUP"]) process.removeAllListeners(s);
  process.kill(process.pid, signal);
});
