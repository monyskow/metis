// Process helpers shared by the scripts in scripts/.

import { execFileSync, spawn } from "node:child_process";
import { rmSync } from "node:fs";

// SetupError is a problem with the setup (arguments, binaries, a process
// that does not start), not with what the script checks or measures.
export class SetupError extends Error {}

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// withTimeout resolves with what promise resolves with, or "timeout" after
// ms. The timer does not outlive the promise.
export function withTimeout(promise, ms) {
  let timer;
  const timeout = new Promise((r) => (timer = setTimeout(() => r("timeout"), ms)));
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer));
}

// start spawns a process; exited resolves with {code, signal, error}, also
// when the spawn itself fails.
export function start(cmd, args, opts) {
  const p = spawn(cmd, args, opts);
  const exited = new Promise((r) => {
    p.on("error", (error) => r({ code: null, signal: null, error }));
    p.on("exit", (code, signal) => r({ code, signal }));
  });
  return { p, exited };
}

// killTree ends a process and all its children on Windows (taskkill /T),
// which has no SIGTERM and where killing the parent leaves its children
// running. A process that is already gone is fine.
export function killTree(p) {
  try {
    execFileSync("taskkill", ["/T", "/F", "/PID", String(p.pid)], { stdio: "ignore" });
  } catch {
    // already gone
  }
}

// removeTemp removes a script's temp folder (metis workspace, DuckDB files,
// Chrome profile). On Windows a process that just exited can keep its files
// locked for a moment, so rmSync retries on EBUSY and the like (about 5 s
// in all). It returns the error when the folder still cannot be removed: a
// leftover temp folder is worth a warning, not a failed run.
export function removeTemp(dir) {
  try {
    rmSync(dir, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
    return null;
  } catch (e) {
    return e;
  }
}
