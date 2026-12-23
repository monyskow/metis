#!/usr/bin/env node
// The serve part of scripts/smoke.sh: run `metis serve -no-open` from a
// distribution on a workspace where examples/shop has run, with the serve
// flags given after the workspace (for example -db FILE), check that the UI
// answers 403 without the token of the printed link, load the UI page,
// run a query through the HTTP API the UI uses, check that SQL through it
// cannot undo the extension lock-down (#58), check that serve started no
// program other than the bundled duckdb, then stop serve. serve's output is
// printed at the end, also when a check fails, and serve is always stopped.
//
// Needs Node 18+ (global fetch). No npm packages.
//
// Usage: node scripts/smoke-serve.mjs DIST WORKSPACE [serve flags...]
// Exit codes: 0 ok, 1 a check failed, 2 setup error.
//
// On Windows there is no SIGTERM: serve is stopped with taskkill /T /F and
// its exit code is not checked (#37).

import { execFileSync } from "node:child_process";
import { mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { SetupError } from "./lib/proc.mjs";
import { findDist, openLink, startServe, stopServe, uiKey } from "./lib/serve.mjs";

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

// checkLockedDown runs the #58 checks through /api/: the engine started
// with -unsigned, but its first SQL turned unsigned extensions off and,
// after LOAD httpserver, forbade new extension repositories. SQL must not
// undo that, a tampered extension must not load, and mssql still must.
async function checkLockedDown(dist, ws, api) {
  const sql = (s) => s.replaceAll("\\", "/");
  const settings = await api(
    "SELECT current_setting('allow_unsigned_extensions'), current_setting('allow_extension_repositories')",
  );
  console.log(`settings: ${settings.body}`);
  let got;
  try {
    got = JSON.stringify(JSON.parse(settings.body).data[0]);
  } catch {
    got = settings.body;
  }
  check(got === '[false,"forbidden"]', `unsigned and repositories settings are ${got}, want [false,"forbidden"]`);

  const ext = join(dist, "extensions");
  const [ver] = readdirSync(ext);
  const [plat] = readdirSync(join(ext, ver));
  const mssql = join(ext, ver, plat, "mssql.duckdb_extension");
  const root = join(ws, "tmp", "tampered");
  const tampered = join(root, ver, plat, "mssql.duckdb_extension");
  // Written, not copied: a copy would keep the read-only mode smoke.sh
  // gives the tool folder.
  rmSync(root, { recursive: true, force: true });
  mkdirSync(dirname(tampered), { recursive: true });
  const b = readFileSync(mssql);
  b[b.length >> 1] ^= 0xff;
  writeFileSync(tampered, b);
  writeFileSync(`${tampered}.info`, readFileSync(`${mssql}.info`));

  const key = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAmWRL7Nbf52fA+tthCdnEvkg3tZ3rbiGYbPp76W+sf+ys+hlIEaHKzs9Hu7l+OlDcmFQdtooFEmX836BV4cedEOQ0Y/8TuXOaGuDkpJiBfErQUn2M61kjDXw4nBXZqKeJwWK3remBUsSWdrgj3Dx654yQTzz/FthThtQWhAQ/izmkqPu4YgA58R9G0IFR7/n6UAWaIBmnvjH55fw43jOOUQtN/JsiI4Gs8pT6xUU0TzBnXB2+0AeR9jYZpnw6yFcrT+9RuDHMLAjcSXfCI+ftvCYZnZDqL9c719o58vBp6WsE/FKhxaZVjjxno1bdtEJYlKOLEtTmr3bfh5/QXrVfiQIDAQAA";
  const refused = [
    "SET allow_unsigned_extensions = true",
    `SET extension_repository_directory = '${sql(join(ws, "tmp"))}'`,
    "SET allow_extension_repositories = 'allowed'",
    `CREATE EXTENSION REPOSITORY own WITH PREFIX 'http://127.0.0.1:9' USING PUBLIC KEY '${key}'`,
    `LOAD '${sql(tampered)}'`,
    `SET extension_directories = ['${sql(root)}']; LOAD mssql`,
  ];
  for (const s of refused) {
    const r = await api(s);
    console.log(`refused? ${s.slice(0, 60)}: ${r.status} ${r.body.split("\n")[0].slice(0, 160)}`);
    check(r.status !== 200, `${s} ran through /api/`);
  }
  for (const s of [`SET extension_directories = ['${sql(ext)}']`, "LOAD mssql"]) {
    const r = await api(s);
    check(r.status === 200, `${s} failed through /api/: ${r.status} ${r.body}`);
  }
  const loaded = await api(
    "SELECT count(*) FROM duckdb_extensions() WHERE loaded AND extension_name IN ('mssql', 'httpserver')",
  );
  check(/\[2\]/.test(loaded.body), `mssql and httpserver not both loaded: ${loaded.body}`);
}

async function main(distArg, ws, extra) {
  const { bin, dist } = findDist(distArg);
  const serve = startServe(bin, ws, extra);
  let stopped = false;
  try {
    const url = await serve.waitURL(60_000);
    console.log(`serve is at ${url}`);

    for (const path of ["", "env.js", "api/", "?token=wrong"]) {
      const r = await request(`${url}${path}`);
      check(r.status === 403 && r.body.includes("printed in the terminal"), `GET /${path} without the token gave ${r.status}: ${r.body}`);
    }
    const cookie = await openLink(serve.link);

    const page = await request(url, { headers: { cookie } });
    check(page.status === 200 && /<html/i.test(page.body), `GET / gave ${page.status}, not the UI page`);

    // On the source sources.sql attaches, so the engine and the workspace
    // are both in the answer.
    const key = await uiKey(url, cookie);
    const q = await request(`${url}api/`, {
      method: "POST",
      headers: { cookie, "X-API-Key": key, format: "JSONCompact" },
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

    await checkLockedDown(dist, ws, (sql) =>
      request(`${url}api/`, {
        method: "POST",
        headers: { cookie, "X-API-Key": key, format: "JSONCompact" },
        body: sql,
      }),
    );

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

const [dist, ws, ...extra] = process.argv.slice(2);
if (!dist || !ws) {
  console.error("usage: node scripts/smoke-serve.mjs DIST WORKSPACE [serve flags...]");
  process.exit(2);
}
try {
  await main(dist, ws, extra);
} catch (e) {
  console.log(`::error::${e instanceof CheckError || e instanceof SetupError ? e.message : e.stack}`);
  process.exit(e instanceof SetupError ? 2 : 1);
}
