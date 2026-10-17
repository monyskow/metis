#!/usr/bin/env node
// Measure how long the metis UI takes to load the catalog (issue #11).
//
// Duck-UI loads the catalog of the metis connection with one request per
// database (information_schema.tables) and then one DESCRIBE per table, one
// after another, and httpserver answers one request at a time. This script
// times that on a real `metis serve`, driven in headless Chrome over the
// DevTools protocol (the same way as scripts/check-offline-ui.mjs):
//
//   engine     `metis serve` started -> engine ready (serve prints the UI URL)
//   connected  -> Duck-UI shows "metis" as the current connection
//   catalog    -> the last DESCRIBE answered (Duck-UI's catalog loop is over);
//                 a catalog request httpserver refuses ends the run
//   explorer   -> the explorer entry of the attached database counts all
//                 tables and lists a row for each (a MutationObserver in
//                 the page notes it; the script never scans the page DOM
//                 while the catalog loads)
//   query      -> a query typed right after "connected" shows its result
//                 (Duck-UI shows "connected" only once the catalog is
//                 loaded); it runs once more later, both latencies printed
//   reload     a CREATE run from the UI makes Duck-UI load the whole
//              catalog again: its time, and a query's latency meanwhile
//
// Every POST to /api/ is recorded with its SQL and its time, grouped as
// SHOW DATABASES, information_schema, DESCRIBE and other.
//
// Sources:
//   -sources FILE     use FILE as sources.sql (for example an mssql ATTACH);
//                     the database to wait for in the explorer is -db
//   -generate KIND:N  build a local source with N tables in the temporary
//                     workspace and ATTACH it as "bench": KIND is duckdb
//                     (five schemas) or sqlite (one schema, schema name as a
//                     table prefix). Same shape as -print-tsql.
//   -print-tsql N     print T-SQL that creates the same N tables (five
//                     schemas dbo/sales/hr/ops/fin, 5 to 30 columns, mixed
//                     types) plus 10 views in the current SQL Server
//                     database, and exit. Run it with sqlcmd.
//
// Needs Node 22+ (global WebSocket) and Chrome or Chromium. No npm packages.
//
// Usage:
//   node scripts/bench-catalog.mjs -generate duckdb:1000
//   node scripts/bench-catalog.mjs -print-tsql 5000 > gen.sql
//   sqlcmd -S host,port -U sa -d bench5000 -C -i gen.sql
//   node scripts/bench-catalog.mjs -sources my-sources.sql -db erp
// Options:
//   -dist DIR       distribution folder from scripts/build.sh (default:
//                   $METIS_HOME, else the newest dist/metis-*-<host platform>)
//   -chrome PATH    browser binary (default: $CHROME, else a known location)
//   -db NAME        attached database to wait for (default: bench)
//   -timeout SEC    give up after SEC seconds (default 1800)
//   -json FILE      also write the results as JSON
//   -keep           keep the temporary folder (workspace, browser profile)
// Exit codes: 0 measured, 1 the UI flow failed or timed out, 2 setup error.
// The environment is passed to metis serve, so getenv() in -sources works.
// For SQL Server, each DESCRIBE sends a query SQL Server compiles anew when
// its plan cache is cold: run `DBCC FREEPROCCACHE` first for the cold case.
// Results of issue #11 are in docs/architecture.md, "Catalog load time".

import { spawn, execFileSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { arch, cpus, release, tmpdir, totalmem } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// The query of run n shows the marker metis-bench-<n>, which is not in
// its text, so a hit is a result cell and never the editor.
const marker = (n) => `metis-bench-${n}`;
const querySQL = (n) => `SELECT 'metis-bench-' || (${n} + 0) AS answer`;
const SCHEMAS = ["dbo", "sales", "hr", "ops", "fin"];

class SetupError extends Error {}

let t0 = Date.now();
const since = (t) => (t == null ? null : (t - t0) / 1000);
const log = (...a) => console.error(`bench-catalog: ${((Date.now() - t0) / 1000).toFixed(1).padStart(7)}s`, ...a);

function parseArgs(argv) {
  const o = { dist: process.env.METIS_HOME, chrome: process.env.CHROME, db: "bench", timeout: 1800, keep: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i].replace(/^--?/, "");
    const val = () => {
      if (i + 1 >= argv.length) throw new SetupError(`-${a} needs a value`);
      return argv[++i];
    };
    if (a === "dist") o.dist = val();
    else if (a === "chrome") o.chrome = val();
    else if (a === "sources") o.sources = val();
    else if (a === "db") o.db = val();
    else if (a === "timeout") o.timeout = Number(val());
    else if (a === "json") o.json = val();
    else if (a === "keep") o.keep = true;
    else if (a === "print-tsql") o.printTsql = Number(val());
    else if (a === "generate") {
      const m = /^(duckdb|sqlite):(\d+)$/.exec(val());
      if (!m) throw new SetupError("-generate wants duckdb:N or sqlite:N");
      o.generate = { kind: m[1], n: Number(m[2]) };
    } else throw new SetupError(`unknown argument ${argv[i]}`);
  }
  if (o.printTsql !== undefined) {
    if (!(o.printTsql > 0)) throw new SetupError("-print-tsql wants a table count");
    return o;
  }
  if (!o.sources === !o.generate) throw new SetupError("give exactly one of -sources FILE or -generate KIND:N");
  if (!(o.timeout > 0)) throw new SetupError("bad -timeout");
  return o;
}

// shape describes table i (1-based) of a generated catalog: the same in
// every source, so mssql, duckdb and sqlite runs compare.
function shape(i) {
  const schema = SCHEMAS[i % 5];
  const name = `t${String(i).padStart(5, "0")}`;
  const ncols = ((i * 7) % 26) + 5;
  const cols = [];
  for (let k = 2; k <= ncols; k++) cols.push({ name: `c${k}`, type: (i + k) % 8 });
  return { schema, name, cols };
}

const TSQL_TYPES = ["int", "bigint", "nvarchar(100)", "decimal(18,2)", "datetime2", "bit", "uniqueidentifier", "date"];
const DUCK_TYPES = ["INTEGER", "BIGINT", "VARCHAR", "DECIMAL(18,2)", "TIMESTAMP", "BOOLEAN", "UUID", "DATE"];

function tsql(n) {
  const out = ["SET NOCOUNT ON;"];
  for (const s of SCHEMAS.slice(1)) out.push(`IF SCHEMA_ID('${s}') IS NULL EXEC('CREATE SCHEMA ${s}');`);
  out.push("GO");
  for (let i = 1; i <= n; i++) {
    const t = shape(i);
    const cols = ["id int NOT NULL PRIMARY KEY", ...t.cols.map((c) => `${c.name} ${TSQL_TYPES[c.type]}`)];
    out.push(`IF OBJECT_ID('${t.schema}.${t.name}') IS NULL CREATE TABLE ${t.schema}.${t.name} (${cols.join(", ")});`);
    if (i % 500 === 0) out.push("GO");
  }
  out.push("GO");
  for (const v of views(n)) out.push(`CREATE OR ALTER VIEW dbo.${v.name} AS SELECT * FROM dbo.${v.table};`, "GO");
  return `${out.join("\n")}\n`;
}

// views returns 10 views over dbo tables (every fifth table is in dbo).
function views(n) {
  const out = [];
  for (let i = 1; i <= 10 && i * 5 <= n; i++) out.push({ name: `v${String(i).padStart(2, "0")}`, table: shape(i * 5).name });
  return out;
}

// localSQL creates the tables in the database `bench` (attached by the
// caller). SQLite has no schemas: the schema becomes a table name prefix.
function localSQL(kind, n) {
  const q = (t) => (kind === "sqlite" ? `bench.${t.schema}_${t.name}` : `bench.${t.schema}.${t.name}`);
  const out = ["BEGIN;"];
  if (kind === "duckdb") for (const s of SCHEMAS) out.push(`CREATE SCHEMA bench.${s};`);
  for (let i = 1; i <= n; i++) {
    const t = shape(i);
    const cols = ["id INTEGER NOT NULL PRIMARY KEY", ...t.cols.map((c) => `${c.name} ${DUCK_TYPES[c.type]}`)];
    out.push(`CREATE TABLE ${q(t)} (${cols.join(", ")});`);
  }
  for (const v of views(n)) {
    const name = kind === "sqlite" ? `bench.dbo_${v.name}` : `bench.dbo.${v.name}`;
    // SQLite views cannot name the database.
    const from = kind === "sqlite" ? `dbo_${v.table}` : `bench.dbo.${v.table}`;
    out.push(`CREATE VIEW ${name} AS SELECT * FROM ${from};`);
  }
  out.push("COMMIT;");
  return `${out.join("\n")}\n`;
}

function hostPlatform() {
  const os = { darwin: "osx", linux: "linux", win32: "windows" }[process.platform];
  const a = { arm64: "arm64", x64: "amd64" }[arch()];
  return `${os}_${a}`;
}

function findDist(dist) {
  if (!dist) {
    const root = join(repo, "dist");
    const suffix = `-${hostPlatform()}`;
    const dirs = existsSync(root)
      ? readdirSync(root)
          .filter((d) => d.startsWith("metis-") && d.endsWith(suffix))
          .map((d) => join(root, d))
      : [];
    dirs.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
    dist = dirs[0];
    if (!dist) throw new SetupError(`no dist/metis-*${suffix}: run scripts/build.sh or pass -dist / METIS_HOME`);
  }
  const exe = process.platform === "win32" ? ".exe" : "";
  const bin = join(dist, `metis${exe}`);
  if (!existsSync(bin)) throw new SetupError(`no metis binary in ${dist}`);
  return { dist: resolve(dist), bin, duckdb: join(dist, "bin", `duckdb${exe}`) };
}

function findChrome(chrome) {
  if (chrome) {
    if (!existsSync(chrome)) throw new SetupError(`no Chrome at ${chrome}`);
    return chrome;
  }
  const paths = {
    darwin: [
      "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
      "/Applications/Chromium.app/Contents/MacOS/Chromium",
    ],
    win32: [
      `${process.env.PROGRAMFILES}\\Google\\Chrome\\Application\\chrome.exe`,
      `${process.env.LOCALAPPDATA}\\Google\\Chrome\\Application\\chrome.exe`,
    ],
  }[process.platform];
  for (const p of paths || []) if (existsSync(p)) return p;
  for (const name of ["google-chrome", "google-chrome-stable", "chromium", "chromium-browser"]) {
    try {
      return execFileSync("which", [name], { encoding: "utf8" }).trim();
    } catch {
      // try the next one
    }
  }
  throw new SetupError("no Chrome found: pass -chrome or set CHROME");
}

function start(cmd, args, opts) {
  const p = spawn(cmd, args, opts);
  const exited = new Promise((r) => {
    p.on("error", (error) => r({ code: null, error }));
    p.on("exit", (code, signal) => r({ code, signal }));
  });
  return { p, exited };
}

// generate builds bench.duckdb or bench.sqlite in the workspace with the
// distribution's own DuckDB and returns the sources.sql that attaches it.
function generate(env, { kind, n }) {
  const ext = join(env.dist, "extensions").replaceAll("\\", "/");
  const file = kind === "sqlite" ? "bench.sqlite" : "bench.duckdb";
  const attach = (opts) => `ATTACH '${file}' AS bench${opts.length ? ` (${opts.join(", ")})` : ""};\n`;
  const type = kind === "sqlite" ? ["TYPE sqlite"] : [];
  const setup =
    `SET extension_directory = '${ext}';\nSET autoinstall_known_extensions = false;\n` +
    `${attach(type)}${localSQL(kind, n)}`;
  const gen = join(env.ws, "tmp-generate.sql");
  writeFileSync(gen, setup);
  log(`generating ${n} tables in ${file}`);
  execFileSync(env.duckdb, ["-bail", "-batch", "-init", process.platform === "win32" ? "NUL" : "/dev/null", "-f", gen], {
    cwd: env.ws,
    stdio: ["ignore", "ignore", "inherit"],
  });
  rmSync(gen);
  return attach([...type, "READ_ONLY"]);
}

// startServe runs metis serve. stdout and stderr are kept apart, so a
// chunk of one never splits the "ui http://..." line of the other.
function startServe(bin, ws) {
  const { p, exited } = start(bin, ["serve", "-w", ws, "-no-open"], { stdio: ["ignore", "pipe", "pipe"] });
  let stdout = "";
  let stderr = "";
  const s = { p, exited, output: () => `${stdout}${stderr ? `--- stderr\n${stderr}` : ""}`, url: null, readyAt: null };
  p.stdout.on("data", (b) => {
    stdout += b;
    const m = !s.url && stdout.match(/^ui\s+(http:\/\/127\.0\.0\.1:\d+\/)$/m);
    if (m) {
      s.url = m[1];
      s.readyAt = Date.now();
    }
  });
  p.stderr.on("data", (b) => (stderr += b));
  return s;
}

function startChrome(chrome, profile) {
  const args = [
    "--headless=new",
    `--user-data-dir=${profile}`,
    "--remote-debugging-port=0",
    "--no-first-run",
    "--no-default-browser-check",
    "--disable-background-networking",
    "--disable-component-update",
    "--disable-default-apps",
    "--disable-sync",
    "--disable-extensions",
    "--password-store=basic",
    "--use-mock-keychain",
    "--window-size=1500,950",
    "about:blank",
  ];
  if (process.platform === "linux" && process.env.CI) args.unshift("--no-sandbox");
  return start(chrome, args, { stdio: "ignore" });
}

async function devtoolsURL(profile, exited) {
  const file = join(profile, "DevToolsActivePort");
  let gone = null;
  exited.then((r) => (gone = r));
  for (const deadline = Date.now() + 30_000; Date.now() < deadline && !gone; await sleep(100)) {
    if (!existsSync(file)) continue;
    const [port, path] = readFileSync(file, "utf8").split("\n");
    if (port && path) return `ws://127.0.0.1:${port}${path}`;
  }
  const why = gone?.error ? gone.error.message : gone ? `exited with code ${gone.code}` : "no DevToolsActivePort";
  throw new SetupError(`Chrome did not start: ${why}`);
}

// CDP is a minimal DevTools Protocol client with flattened sessions.
class CDP {
  constructor(ws) {
    this.ws = ws;
    this.id = 0;
    this.pending = new Map();
    this.handlers = [];
    ws.onmessage = (m) => {
      const d = JSON.parse(m.data);
      if (d.id !== undefined) {
        const p = this.pending.get(d.id);
        if (!p) return;
        this.pending.delete(d.id);
        if (d.error) p.reject(new Error(`${p.method}: ${d.error.message}`));
        else p.resolve(d.result);
        return;
      }
      for (const h of this.handlers) h(d.method, d.params, d.sessionId);
    };
  }

  static async connect(url) {
    const ws = new WebSocket(url);
    await new Promise((ok, fail) => {
      ws.onopen = ok;
      ws.onerror = () => fail(new SetupError(`cannot connect to ${url}`));
    });
    return new CDP(ws);
  }

  on(h) {
    this.handlers.push(h);
  }

  send(method, params = {}, sessionId, timeout = 30_000) {
    const id = ++this.id;
    this.ws.send(JSON.stringify({ id, method, params, sessionId }));
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject, method });
      setTimeout(() => {
        if (this.pending.delete(id)) reject(new Error(`${method}: no answer in ${timeout} ms`));
      }, timeout);
    });
  }
}

function kindOf(sql) {
  const s = sql.trim();
  if (/^DESCRIBE\b/i.test(s)) return "describe";
  if (/^SHOW DATABASES\b/i.test(s)) return "databases";
  if (/information_schema\.tables/i.test(s)) return "tables";
  return "other";
}

// rowCount counts the rows of an httpserver answer: JSONCompact or NDJSON.
function rowCount(body) {
  try {
    const d = JSON.parse(body);
    if (Array.isArray(d?.data)) return d.data.length;
    if (Array.isArray(d)) return d.length;
  } catch {
    // NDJSON
  }
  return body.split("\n").filter((l) => l.trim()).length;
}

function postData(req) {
  if (req.postData !== undefined) return req.postData;
  if (req.postDataEntries) {
    return req.postDataEntries.map((e) => (e.bytes ? Buffer.from(e.bytes, "base64").toString("utf8") : "")).join("");
  }
  return null;
}

// ApiLog records every POST to /api/ from the UI page.
class ApiLog {
  constructor(cdp) {
    this.cdp = cdp;
    this.open = new Map(); // sid:requestId -> {kind, sql, at}
    this.done = [];
    this.databases = null; // rows of SHOW DATABASES
    this.tableRows = 0; // sum of rows of information_schema.tables answers
    this.tablesDone = 0;
    this.describeDone = 0;
    this.catalogEnd = 0; // latest end of a counted catalog request
    this.catalogAt = null;
    this.error = null; // first catalog request httpserver refused
  }

  // response keeps the HTTP status; loadingFinished does not carry it.
  response(sid, p) {
    const r = this.open.get(`${sid}:${p.requestId}`);
    if (r) r.status = p.response.status;
  }

  // willBeSent records a request. Its SQL may need one more CDP call;
  // r.ready resolves once the kind is known, and finished waits for it.
  willBeSent(sid, p) {
    if (p.request.method !== "POST" || !new URL(p.request.url).pathname.startsWith("/api")) return;
    const r = { kind: "other", sql: "", at: Date.now() };
    this.open.set(`${sid}:${p.requestId}`, r);
    const sql = postData(p.request);
    r.ready = (
      sql != null
        ? Promise.resolve(sql)
        : this.cdp
            .send("Network.getRequestPostData", { requestId: p.requestId }, sid)
            .then((x) => x.postData)
            .catch(() => "")
    ).then((text) => {
      r.sql = text;
      r.kind = kindOf(text);
    });
  }

  // finished counts a request. It awaits CDP calls, so requests can be
  // counted in another order than they ended: catalogAt is the latest end
  // of all counted catalog requests, not the end of the last one counted.
  async finished(sid, p, failed) {
    const key = `${sid}:${p.requestId}`;
    const r = this.open.get(key);
    if (!r) return;
    r.end = Date.now();
    await r.ready;
    const ok = !failed && r.status >= 200 && r.status < 300;
    r.failed = !ok;
    const catalog = r.kind !== "other";
    if (catalog || !ok) {
      const body = await this.cdp
        .send("Network.getResponseBody", { requestId: p.requestId }, sid)
        .then((x) => (x.base64Encoded ? Buffer.from(x.body, "base64").toString("utf8") : x.body))
        .catch(() => "");
      if (ok) r.rows = rowCount(body);
      else if (catalog && !this.error) {
        // Duck-UI goes on without that part of the catalog, so the numbers
        // would describe a smaller catalog than the source has.
        const why = failed ? "request failed" : `HTTP ${r.status}`;
        this.error = `${r.sql.trim().slice(0, 120)}: ${why}: ${body.trim().slice(0, 500)}`;
      }
    }
    this.open.delete(key);
    this.done.push(r);
    if (catalog) this.catalogEnd = Math.max(this.catalogEnd, r.end);
    if (r.kind === "databases" && this.databases === null) this.databases = r.rows ?? 0;
    if (r.kind === "tables") {
      this.tablesDone++;
      this.tableRows += r.rows ?? 0;
    }
    if (r.kind === "describe") this.describeDone++;
    if (
      this.catalogAt === null &&
      this.databases !== null &&
      this.tablesDone >= this.databases &&
      this.describeDone >= this.tableRows
    ) {
      this.catalogAt = this.catalogEnd;
    }
  }

  // check throws when a catalog request failed.
  check() {
    if (this.error) throw new Error(`catalog request failed: ${this.error}`);
  }

  summary() {
    const by = {};
    for (const r of this.done) {
      const s = (by[r.kind] ??= { count: 0, failed: 0, totalMs: 0, maxMs: 0 });
      const ms = r.end - r.at;
      s.count++;
      if (r.failed) s.failed++;
      s.totalMs += ms;
      s.maxMs = Math.max(s.maxMs, ms);
    }
    return by;
  }
}

class UI {
  constructor(cdp, sid) {
    this.cdp = cdp;
    this.sid = sid;
  }

  async eval(expr, timeout = 30_000) {
    const r = await this.cdp.send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true }, this.sid, timeout);
    return r?.result?.value;
  }

  center(pred, sel = "button, a, [role=button], .cm-content, input") {
    return this.eval(`(() => {
      const el = [...document.querySelectorAll(${JSON.stringify(sel)})].findLast((e) => ${pred});
      if (!el) return null;
      el.scrollIntoView({ block: "center" });
      const b = el.getBoundingClientRect();
      return [b.x + b.width / 2, b.y + b.height / 2];
    })()`);
  }

  async waitFor(what, pred, timeout, every = 100) {
    for (const deadline = Date.now() + timeout; Date.now() < deadline; await sleep(every)) {
      const r = await this.center(pred);
      if (r) return r;
    }
    throw new Error(`UI: no ${what} after ${timeout / 1000} s`);
  }

  async click(at) {
    for (const type of ["mousePressed", "mouseReleased"]) {
      await this.cdp.send("Input.dispatchMouseEvent", { type, x: at[0], y: at[1], button: "left", clickCount: 1 }, this.sid);
    }
  }

  type(text) {
    return this.cdp.send("Input.insertText", { text }, this.sid);
  }

  editorText() {
    return this.eval(`[...document.querySelectorAll(".cm-content")].at(-1)?.innerText ?? ""`);
  }

  async clearEditor() {
    for (const k of [
      { key: "a", code: "KeyA", windowsVirtualKeyCode: 65, commands: ["selectAll"] },
      { key: "Backspace", code: "Backspace", windowsVirtualKeyCode: 8, commands: ["deleteBackward"] },
    ]) {
      await this.cdp.send("Input.dispatchKeyEvent", { type: "rawKeyDown", ...k }, this.sid);
      await this.cdp.send("Input.dispatchKeyEvent", { type: "keyUp", key: k.key, code: k.code, windowsVirtualKeyCode: k.windowsVirtualKeyCode }, this.sid);
    }
  }

  // shows reports whether a leaf element shows text.
  shows(text) {
    return this.eval(`[...document.querySelectorAll("body *")].some((e) => e.childElementCount === 0 && e.textContent.trim() === ${JSON.stringify(text)})`);
  }

  // run types sql into the editor and clicks Run. Duck-UI runs the
  // statement at the cursor, so sql is one statement.
  async run(sql) {
    const norm = (s) => (s ?? "").replace(/\s+/g, " ").trim();
    for (let attempt = 1; ; attempt++) {
      if (attempt > 5) throw new Error("UI: the SQL editor takes no input");
      await this.click(await this.waitFor("SQL editor", `e.classList.contains("cm-content")`, 60_000));
      await this.clearEditor();
      await this.type(sql);
      await sleep(200);
      if (norm(await this.editorText()) === norm(sql)) break;
    }
    const clicked = Date.now();
    await this.click(await this.waitFor("Run button", `(e.title || "").startsWith("Run the selection")`, 10_000));
    return clicked;
  }

  // query runs query n and returns when its result shows.
  async query(n, timeout) {
    const clicked = await this.run(querySQL(n));
    for (const deadline = Date.now() + timeout; Date.now() < deadline; await sleep(100)) {
      if (await this.shows(marker(n))) return { clicked, shown: Date.now() };
    }
    throw new Error(`UI: query result not shown in ${timeout / 1000} s`);
  }
}

// watcher is installed in the page before it loads. A MutationObserver
// notes when the metis connection becomes current and every change of the
// explorer entry of database db: its table count and how many table rows
// it lists. The script polls only window.__bench, so it never scans the
// DOM of the page it measures.
function watcher(db) {
  return `(() => {
    const db = ${JSON.stringify(db)};
    const b = (window.__bench = { connectedAt: null, explorer: [], stop: false });
    let last = "";
    const look = () => {
      if (b.stop) return obs.disconnect();
      const conn = window.env?.DUCK_UI_EXTERNAL_CONNECTION_NAME;
      if (!b.connectedAt && conn && document.querySelector('[aria-label="Switch connection, current: ' + conn + '"]')) {
        b.connectedAt = Date.now();
      }
      const tree = document.querySelector('ul[role=tree][aria-label="Database schema"]');
      if (!tree) return;
      for (const li of tree.children) {
        if (li.querySelector(":scope > button span.font-medium")?.textContent.trim() !== db) continue;
        const count = Number.parseInt(li.querySelector(":scope > button span.tabular-nums")?.textContent, 10);
        const listed = li.querySelectorAll(":scope > ul[role=group] > li[role=treeitem]").length;
        const key = count + "/" + listed;
        if (key !== last) {
          last = key;
          b.explorer.push({ at: Date.now(), count, listed });
        }
      }
    };
    const obs = new MutationObserver(look);
    const start = () => obs.observe(document.documentElement, { childList: true, subtree: true, attributes: true, attributeFilter: ["aria-label"] });
    if (document.documentElement) start();
    else document.addEventListener("readystatechange", start, { once: true });
  })()`;
}

async function measure(opts, env) {
  execFileSync(env.bin, ["init", env.ws], { stdio: "ignore" });
  const sources = opts.generate ? generate(env, opts.generate) : readFileSync(opts.sources, "utf8");
  writeFileSync(join(env.ws, "sources.sql"), sources);

  // Chrome starts first, so its start-up is not part of the numbers.
  env.browser = startChrome(env.chrome, env.profile);
  const cdp = await CDP.connect(await devtoolsURL(env.profile, env.browser.exited));
  env.cdp = cdp;
  const api = new ApiLog(cdp);
  const pages = new Map();
  cdp.on((method, p, sid) => {
    switch (method) {
      case "Target.attachedToTarget": {
        const s = p.sessionId;
        if (p.targetInfo.type === "page") pages.set(p.targetInfo.targetId, s);
        (async () => {
          const ignore = () => {};
          await cdp.send("Network.enable", { maxPostDataSize: 65536 }, s).catch(ignore);
          if (p.targetInfo.type === "page") await cdp.send("Page.enable", {}, s).catch(ignore);
          await cdp.send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: true, flatten: true }, s).catch(ignore);
          await cdp.send("Runtime.runIfWaitingForDebugger", {}, s).catch(ignore);
        })();
        break;
      }
      case "Network.requestWillBeSent":
        api.willBeSent(sid, p);
        break;
      case "Network.responseReceived":
        api.response(sid, p);
        break;
      case "Network.loadingFinished":
        api.finished(sid, p, false);
        break;
      case "Network.loadingFailed":
        api.finished(sid, p, true);
        break;
      case "Page.javascriptDialogOpening":
        cdp.send("Page.handleJavaScriptDialog", { accept: true }, sid).catch(() => {});
        break;
    }
  });
  await cdp.send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: true, flatten: true });
  const { targetId } = await cdp.send("Target.createTarget", { url: "about:blank" });
  for (const deadline = Date.now() + 10_000; !pages.has(targetId); await sleep(50)) {
    if (Date.now() > deadline) throw new SetupError("new tab did not attach");
  }
  const ui = new UI(cdp, pages.get(targetId));
  env.ui = ui;

  t0 = Date.now();
  const res = { serveStart: 0 };
  env.serve = startServe(env.bin, env.ws);
  for (const deadline = Date.now() + 600_000; !env.serve.url; await sleep(20)) {
    const gone = await Promise.race([env.serve.exited, sleep(0).then(() => null)]);
    if (gone || Date.now() > deadline) throw new SetupError(`metis serve did not print its URL\n${env.serve.output()}`);
  }
  res.engine = since(env.serve.readyAt);
  log(`engine ready, ${env.serve.url}`);

  const deadline = t0 + opts.timeout * 1000;
  const left = () => Math.max(1000, deadline - Date.now());
  await cdp.send("Page.enable", {}, ui.sid);
  await cdp.send("Page.addScriptToEvaluateOnNewDocument", { source: watcher(opts.db) }, ui.sid);
  await cdp.send("Page.navigate", { url: env.serve.url }, ui.sid);
  const name = `e.placeholder === "Your name"`;
  const card = `e.textContent.trim().startsWith("SQL query")`;
  await ui.waitFor("profile form or SQL card", `(${name}) || (${card})`, 60_000);
  const form = await ui.center(name);
  if (form) {
    await ui.click(form);
    await ui.type("metis");
    await ui.click(await ui.waitFor("Create profile button", `e.textContent.trim() === "Create profile"`, 10_000));
  }
  const bench = () => ui.eval("window.__bench");
  for (;; await sleep(100)) {
    api.check();
    if (Date.now() > deadline) throw new Error(`no metis connection in ${opts.timeout} s (${api.describeDone} of ${api.tableRows} DESCRIBE)`);
    const b = await bench();
    if (b?.connectedAt) {
      res.connected = since(b.connectedAt);
      break;
    }
  }
  log("connected to metis");

  // First query, typed as soon as the connection is there.
  await ui.click(await ui.waitFor("SQL query card", card, left()));
  const q1 = await ui.query(1, left());
  res.firstQuery = since(q1.shown);
  res.firstQueryMs = q1.shown - q1.clicked;
  res.firstQueryDuringCatalog = api.catalogAt === null || api.catalogAt > q1.clicked;
  log(`first query shown after ${res.firstQueryMs} ms${res.firstQueryDuringCatalog ? ", catalog still loading" : ""}`);

  for (; api.catalogAt === null; await sleep(100)) {
    api.check();
    if (Date.now() > deadline) throw new Error(`catalog not loaded in ${opts.timeout} s (${api.describeDone} of ${api.tableRows} DESCRIBE)`);
  }
  res.catalog = since(api.catalogAt);
  log(`catalog loaded: ${api.describeDone} DESCRIBE`);

  // The explorer is done when its entry for db counts every table and
  // lists a row for each. Duck-UI hides a database without tables when
  // there are others, so with no tables there is nothing to wait for.
  for (; api.tableRows > 0; await sleep(100)) {
    const b = await bench();
    const full = b?.explorer.find((e) => e.count === api.tableRows && e.listed === api.tableRows);
    if (full) {
      res.sidebar = since(full.at);
      res.sidebarCount = full.listed;
      break;
    }
    if (Date.now() > deadline) {
      const e = b?.explorer.at(-1);
      throw new Error(`explorer does not list all ${api.tableRows} tables of ${opts.db}: ${e ? `count ${e.count}, ${e.listed} rows` : "no entry"}`);
    }
  }
  await ui.eval("window.__bench.stop = true");

  const q2 = await ui.query(2, 60_000);
  res.queryAfterMs = q2.shown - q2.clicked;
  res.databases = api.databases;
  res.tables = api.tableRows;
  res.api = api.summary();

  // Duck-UI loads the whole catalog again after any query that starts with
  // CREATE, ALTER, DROP, ATTACH, DETACH, INSTALL or LOAD. Run one, then a
  // plain query while that reload runs.
  const d0 = api.describeDone;
  if (d0 === 0) {
    // Nothing to describe, so a reload sends no DESCRIBE to wait for.
    res.reloadS = null;
    return res;
  }
  const ddl = await ui.run("CREATE OR REPLACE TEMP TABLE metis_bench AS SELECT 1 AS x");
  for (; api.describeDone === d0; await sleep(50)) {
    api.check();
    if (Date.now() > deadline) throw new Error("no catalog reload after CREATE");
  }
  const q4 = await ui.query(4, left());
  res.queryDuringReloadMs = q4.shown - q4.clicked;
  for (;; await sleep(100)) {
    api.check();
    if (Date.now() > deadline) throw new Error(`catalog reload after CREATE did not end: ${api.describeDone - d0} DESCRIBE of ${d0}`);
    const last = api.done.at(-1);
    const busy = [...api.open.values()].some((r) => r.kind !== "other");
    if (api.describeDone >= 2 * d0 && !busy && last && Date.now() - last.end > 1000) break;
  }
  const reload = api.done.filter((r) => r.kind === "describe" && r.at >= ddl);
  res.reloadDescribes = reload.length;
  res.reloadS = Math.max(...reload.map((r) => r.end)) / 1000 - ddl / 1000;
  return res;
}

function fmt(res, opts) {
  const s = (v) => (v == null ? "-" : `${v.toFixed(1)} s`);
  const lines = [
    `source      ${opts.generate ? `${opts.generate.kind}:${opts.generate.n}` : opts.sources}`,
    `catalog     ${res.databases} database(s), ${res.tables} table(s) and view(s)`,
    `engine      ${s(res.engine)}`,
    `connected   ${s(res.connected)}`,
    `first query ${s(res.firstQuery)} (${res.firstQueryMs} ms after Run${res.firstQueryDuringCatalog ? ", while the catalog loaded" : ""})`,
    `catalog     ${s(res.catalog)}`,
    res.sidebar == null
      ? "explorer    - (no tables to list)"
      : `explorer    ${s(res.sidebar)} (${opts.db} lists all ${res.sidebarCount} tables)`,
    `query after ${res.queryAfterMs} ms after Run`,
    res.reloadS == null
      ? "reload      - (no tables)"
      : `reload      ${res.reloadS.toFixed(1)} s, ${res.reloadDescribes} DESCRIBE again after one CREATE; a query meanwhile took ${res.queryDuringReloadMs} ms`,
    "",
    "requests to /api/   count  failed  total s  avg ms  max ms",
  ];
  for (const [k, v] of Object.entries(res.api)) {
    lines.push(
      `${k.padEnd(18)} ${String(v.count).padStart(6)}  ${String(v.failed).padStart(6)}  ${(v.totalMs / 1000).toFixed(1).padStart(7)}  ${(v.totalMs / v.count).toFixed(1).padStart(6)}  ${String(v.maxMs).padStart(6)}`,
    );
  }
  return lines.join("\n");
}

async function main() {
  let opts;
  const env = {};
  let code = 0;
  try {
    opts = parseArgs(process.argv.slice(2));
    if (opts.printTsql !== undefined) {
      process.stdout.write(tsql(opts.printTsql));
      return 0;
    }
    if (typeof WebSocket === "undefined") throw new SetupError("needs Node 22 or newer (global WebSocket)");
    Object.assign(env, findDist(opts.dist));
    env.chrome = findChrome(opts.chrome);
    env.tmp = mkdtempSync(join(tmpdir(), "metis-bench-"));
    env.ws = join(env.tmp, "ws");
    env.profile = join(env.tmp, "chrome");
    const res = await measure(opts, env);
    res.host = { platform: hostPlatform(), os: release(), cpu: cpus()[0]?.model, cpus: cpus().length, memGB: Math.round(totalmem() / 2 ** 30) };
    console.log(fmt(res, opts));
    if (opts.json) writeFileSync(opts.json, `${JSON.stringify({ source: opts.generate ?? opts.sources, ...res }, null, 2)}\n`);
  } catch (e) {
    console.error(`bench-catalog: ${e instanceof SetupError ? "" : "error: "}${e.message}`);
    if (env.serve) console.error(`--- metis serve output\n${env.serve.output()}---`);
    code = e instanceof SetupError ? 2 : 1;
    if (opts) opts.keep = true;
    if (env.ui && env.tmp) {
      const page = await env.ui.eval("document.body.innerText", 10_000).catch(() => null);
      writeFileSync(join(env.tmp, "page.txt"), `${page ?? "(the page could not be read)"}\n`);
    }
  } finally {
    if (env.cdp) await env.cdp.send("Browser.close").catch(() => {});
    env.cdp?.ws.close();
    if (env.browser) await Promise.race([env.browser.exited, sleep(10_000).then(() => env.browser.p.kill("SIGKILL"))]);
    if (env.serve) {
      if (process.platform === "win32") {
        try {
          execFileSync("taskkill", ["/T", "/F", "/PID", String(env.serve.p.pid)], { stdio: "ignore" });
        } catch {
          // already gone
        }
      } else env.serve.p.kill("SIGTERM");
      await Promise.race([env.serve.exited, sleep(15_000).then(() => env.serve.p.kill("SIGKILL"))]);
    }
    if (env.tmp) {
      if (opts?.keep) console.error(`bench-catalog: kept ${env.tmp}`);
      else rmSync(env.tmp, { recursive: true, force: true });
    }
  }
  return code;
}

main().then((code) => process.exit(code));
