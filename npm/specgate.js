#!/usr/bin/env node
// Runs the prebuilt Go binary matching the current OS and architecture.
const { spawnSync } = require("node:child_process");
const { existsSync } = require("node:fs");
const path = require("node:path");
const target = process.platform + "-" + process.arch + (process.platform === "win32" ? ".exe" : "");
const bin = path.join(__dirname, "bin", target);
if (!existsSync(bin)) {
  console.error("specgate does not support " + target);
  process.exit(1);
}
const r = spawnSync(bin, process.argv.slice(2), { stdio: "inherit" });
if (r.error) console.error(r.error.message);
process.exit(r.status === null ? 1 : r.status);
