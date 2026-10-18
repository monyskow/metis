#!/usr/bin/env node
// The serve part of scripts/smoke.sh: run `metis serve -no-open` from a
// distribution on a workspace where examples/shop has run, load the UI page,
// run a query through the HTTP API the UI uses, check that serve started no
// program other than the bundled duckdb, then stop serve. serve's output is
// printed at the end, also when a check fails, and serve is always stopped.
//
// Needs Node 18+ (global fetch). No npm packages.
//
// Usage: node scripts/smoke-serve.mjs DIST WORKSPACE
// Exit codes: 0 ok, 1 a check failed, 2 setup error.
//
// On Windows there is no SIGTERM: serve is stopped with taskkill /T /F and
// its exit code is not checked (#37).

import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { SetupError } from "./lib/proc.mjs";
import { findDist, startServe, stopServe } from "./lib/serve.mjs";

class CheckError extends Error {}
const check = (ok, msg) => {
  if (!ok) throw new CheckError(msg);
};

async function request(url, init = {}) {
  const r = await fetch(url, { ...init, signal: AbortSignal.timeout(30_000) });
  return { status: r.status, body: await r.text() };
}

async function answers(url) {
  try {
    await fetch(url, { signal: AbortSignal.timeout(5_000) });
    return true;
  } catch {
    return false;
  }
}

// children lists the program names of the processes whose parent is pid.
function children(pid) {
  if (process.platform === "win32") {
    // PowerShell caches startup data under the user profile; keep it out
    // of the home folder smoke.sh checks.
    const tmp = tmpdir();
    const out = execFileSync(
      "powershell",
      ["-NoProfile", "-Command", `(Get-CimInstance Win32_Process -Filter "ParentProcessId=${pid}").Name`],
      { encoding: "utf8", env: { ...process.env, USERPROFILE: tmp, APPDATA: tmp, LOCALAPPDATA: tmp } },
    );
    return out.split(/\r?\n/).filter(Boolean);
  }
  // pgrep, not ps: ps is setuid on macOS and sandbox-exec refuses to start
  // it. pgrep exits 1 when there is no match.
  let out = "";
  try {
    out = execFileSync("pgrep", ["-l", "-P", String(pid)], { encoding: "utf8" });
  } catch (e) {
    if (e.status !== 1) throw e;
  }
  return out
    .split("\n")
    .map((l) => l.trim().match(/^\d+\s+(.+)$/))
    .filter(Boolean)
    .map((m) => m[1]);
}

async function main(distArg, ws) {
  const { bin } = findDist(distArg);
  const serve = startServe(bin, ws);
  let stopped = false;
  try {
    const url = await serve.waitURL(60_000);
    console.log(`serve is at ${url}`);

    const page = await request(url);
    check(page.status === 200 && /<html/i.test(page.body), `GET / gave ${page.status}, not the UI page`);

    // On the source sources.sql attaches, so the engine and the workspace
    // are both in the answer.
    const key = readFileSync(join(ws, "tmp", "ui.key"), "utf8").trim();
    const q = await request(`${url}api/`, {
      method: "POST",
      headers: { "X-API-Key": key, format: "JSONCompact" },
      body: "SELECT count(*) AS n FROM shop.orders",
    });
    console.log(`query: ${q.body}`);
    check(q.status === 200, `query gave HTTP ${q.status}`);
    let n;
    try {
      n = Number(JSON.parse(q.body).data[0][0]);
    } catch {
      n = NaN;
    }
    check(n > 0, "query answer is not a row count");

    // Only the bundled duckdb is cut off on Windows (see release.yml), so
    // anything else serve starts would have the network. conhost.exe is the
    // console host Windows starts for a console program.
    const kids = children(serve.p.pid);
    console.log(`serve's child processes: ${kids.join(", ") || "none"}`);
    const others = kids.filter((k) => !/^(duckdb(\.exe)?|conhost\.exe)$/i.test(k));
    check(kids.some((k) => /^duckdb/i.test(k)), "serve has no duckdb child");
    check(others.length === 0, `serve started other programs: ${others.join(", ")}`);

    const how = await stopServe(serve);
    stopped = true;
    console.log(`serve stopped: ${JSON.stringify(how)}`);
    if (process.platform !== "win32") {
      check(how.code === 0, `serve exit ${JSON.stringify(how)} after SIGTERM, want code 0`);
    }
    check(!(await answers(url)), "serve still answers after it was stopped");
  } finally {
    if (!stopped) await stopServe(serve);
    console.log(serve.output());
  }
}

const [dist, ws] = process.argv.slice(2);
if (!dist || !ws) {
  console.error("usage: node scripts/smoke-serve.mjs DIST WORKSPACE");
  process.exit(2);
}
try {
  await main(dist, ws);
} catch (e) {
  console.log(`::error::${e instanceof CheckError || e instanceof SetupError ? e.message : e.stack}`);
  process.exit(e instanceof SetupError ? 2 : 1);
}
