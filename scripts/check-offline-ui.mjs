#!/usr/bin/env node
// Check that the metis UI makes no outbound request.
//
// Runs `metis serve -no-open` from a built distribution on an empty folder,
// drives the UI in headless Chrome over the DevTools protocol (load, create a
// profile metis creates, run a query, see the result, open a notebook), then stops serve
// with SIGTERM and expects a clean exit. Fails on:
//   - a UI that opens at the bare address before the link with the token was
//     opened, a token left in the address bar after it, or a reload or a
//     second tab that does not work without the token (#180);
//   - a way to add a Python notebook cell left visible (the "add cell" menu
//     item, a SQL cell's type badge that still takes clicks), or a Python
//     cell that does not show metis's "Python cells do not work" message;
//   - any request from a page or worker to a host other than 127.0.0.1,
//     localhost or [::1] (CDP Network events), except the known in-browser
//     fetch of the autocomplete WASM extension from extensions.duckdb.org,
//     which the CSP blocks (only when the editor asks for completions in
//     time, so not on every run). The excel and ducklake fetches at start
//     are removed by scripts/build.sh, so they fail the check like any
//     other outbound request;
//   - any <link rel=preconnect|dns-prefetch|prefetch|preload> to such a host
//     left in the page (these never show up as CDP requests);
//   - any connection to the page proxy, a deny-all proxy set on the
//     browser context the UI tab runs in (loopback bypasses a proxy by
//     default, so only outbound traffic reaches it), except the browser's
//     own requests to its default search engine in PROFILE_BACKGROUND. The
//     browser's background traffic that does not belong to that context
//     (time, update, sign-in, telemetry, edge.microsoft.com) goes to a second
//     deny-all proxy set for the whole browser, is refused there and only
//     counted, whatever the host. A probe tab first proves that the UI's
//     context really uses the page proxy (setup error otherwise);
//   - any CSP violation, except that extension fetch and one eval report
//     per page load from assets/store-*.js (zod tests `Function("")` inside try/catch and
//     falls back without eval);
//   - a "[DuckDB] Failed to install" console warning: a failed extension
//     install at start, which for ducklake also shows Duck-UI's "Some
//     extensions failed to load" toast;
//   - Duck-UI's profile screen in the fresh browser, or anything but one
//     profile named metis after the first start and after a reload
//     (static/first-run.js creates it);
//   - anything but one saved query, the SQL Server example, on the metis
//     profile after the first start, or the example back after the check
//     deleted it and reloaded (#151);
//   - a start page that still shows the welcome header, Share live, Duck
//     Brain, Explore with examples, Connect local DuckDB or the Try a
//     dataset, Resources and More from the author sections, or lost Quick
//     start, its SQL query, Notebook and Dashboards cards or the version;
//   - a fresh browser that does not open in the light theme although the
//     operating system prefers dark (the page is made to prefer dark), or a
//     saved dark choice that a reload turns back to light (#150).
//
// Needs Node 22+ (global WebSocket) and Chrome, Chromium or Edge. No npm
// packages.
//
// Usage: node scripts/check-offline-ui.mjs [-dist DIR] [-chrome PATH] [-inject KIND[:URL]]... [-keep]
//   -dist    distribution folder from scripts/build.sh (default: $METIS_HOME,
//            else the newest dist/metis-*-<host platform>)
//   -chrome  browser binary (default: $CHROME, else a well-known location)
//   -inject  test the check itself; the check must then fail. Repeatable.
//            fetch:URL       fetch URL from the UI page
//            tab:URL         open URL in a new tab
//            preconnect:URL  add <link rel=preconnect href=URL> to the UI page
//            script:URL      add <script src=URL> to the UI page
//            inline          add an inline <script> to the UI page
//            eval            run setTimeout("...") (string eval) in the UI page
//   -keep    keep the temp folder (workspace, browser profile, diagnostics)
// When the UI flow fails, the temp folder is kept and diag/ in it holds
// shot.png, dom.html, state.json (URL, localStorage, page text),
// requests.txt (pending and failed requests), trace.txt (timeline of steps,
// clicks, console messages and exceptions) and serve.log.
// Exit codes: 0 ok, 1 the check failed, 2 setup error.
//
// On Windows there is no SIGTERM: serve is stopped with taskkill /T /F. A
// clean shutdown (CTRL+BREAK) is checked by TestWindowsShutdown in cmd/metis.

import { existsSync, mkdirSync, mkdtempSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { CDP, Page, newPage, norm } from "./lib/cdp.mjs";
import { devtoolsURL, findChrome, startChrome, stopChrome } from "./lib/chrome.mjs";
import { SetupError, removeTemp, sleep } from "./lib/proc.mjs";
import { findDist, startServe, stopServe } from "./lib/serve.mjs";

const LOOPBACK = new Set(["127.0.0.1", "localhost", "[::1]"]);
const EXTENSION_HOST = "extensions.duckdb.org";
const EXTENSION_PATH = /\/autocomplete\.duckdb_extension/;
// Duck-UI's warning when an extension install at start fails.
const FAILED_INSTALL = /\[DuckDB\] Failed to install/;
// The one eval probe: zod's JIT check, bundled into the store chunk.
const EVAL_PROBE_SOURCE = /\/assets\/store-[\w-]+\.js$/;
const EVAL_PROBE_TEXT =
  /^(Refused to evaluate a string as JavaScript because 'unsafe-eval' is not an allowed source of script|Evaluating a string as JavaScript violates the following Content Security Policy directive because 'unsafe-eval' is not an allowed source of script)/;
// Chrome flags on top of startChrome's, so Chrome itself makes as little
// background traffic as it can. The deny-all proxies are added in check.
const QUIET_CHROME = [
  "--disable-domain-reliability",
  "--disable-client-side-phishing-detection",
  "--disable-component-extensions-with-background-pages",
  "--disable-field-trial-config",
  "--disable-search-engine-choice-screen",
  "--metrics-recording-only",
  "--no-pings",
  "--no-service-autorun",
  "--disable-features=OptimizationHints,MediaRouter,Translate,AutofillServerCommunication,CertificateTransparencyComponentUpdater,InterestFeedContentSuggestions,PrivacySandboxSettings4,NetworkTimeServiceQuerying",
];
// Hosts the browser itself calls from the UI tab's browser context even on
// about:blank: Chrome preconnects to its default search engine and asks it
// about omnibox features (www.google.com/async/folae), Edge preconnects to
// www.bing.com (seen with Chrome 158 and Edge on osx_arm64). A proxy sees
// only "CONNECT host:443", so these cannot be told apart by frame; exact
// host names are the fallback. A page request to them still fails, because
// it also shows up as a CDP request.
const PROFILE_BACKGROUND = new Set(["www.bing.com", "www.google.com"]);
// A tab in the UI's browser context loads this URL before the UI, to prove
// that the context really uses the page proxy: a browser build or a policy
// may ignore the context's proxy, and then the UI's traffic would go to the
// browser proxy and pass unseen. .invalid never resolves, and through a
// proxy it is never looked up.
const PROXY_PROBE_HOST = "metis-proxy-probe.invalid";
const PROXY_PROBE_URL = `http://${PROXY_PROBE_HOST}/`;
const MARKER = "metis-offline-42";
const SQL = `SELECT 'metis-offline-' || (6 * 7) AS answer`;
// The saved query static/first-run.js gives the metis profile (#151).
const SEEDED_QUERY = {
  name: "SQL Server connection",
  sql_text: [
    "-- TrustServerCertificate=yes accepts a self-signed server certificate.",
    "LOAD mssql;",
    "ATTACH 'Server=host;Database=database;User Id=login;Password=password;TrustServerCertificate=yes' AS db (TYPE mssql, READ_ONLY);",
  ].join("\n"),
};

// trace is a timeline of the run (our steps, clicks, console messages,
// exceptions, failed requests) for the diagnostics written when the UI flow
// fails. It keeps the last TRACE_MAX entries, each cut to TRACE_LEN chars.
const t0 = Date.now();
const TRACE_MAX = 5000;
const TRACE_LEN = 2000;
const trace = [];
let traceDropped = 0;
const note = (kind, text) => {
  let line = `${((Date.now() - t0) / 1000).toFixed(3).padStart(8)}s ${kind} ${text}`;
  if (line.length > TRACE_LEN) line = `${line.slice(0, TRACE_LEN)} [cut]`;
  trace.push(line);
  if (trace.length > TRACE_MAX) {
    trace.shift();
    traceDropped++;
  }
};
const traceText = () =>
  `${traceDropped ? `[${traceDropped} earlier entries dropped]\n` : ""}${trace.join("\n")}\n`;
const log = (...a) => {
  console.log("check-offline-ui:", ...a);
  note("step", a.join(" "));
};

function parseArgs(argv) {
  const o = { dist: process.env.METIS_HOME, chrome: process.env.CHROME, inject: [], keep: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i].replace(/^--?/, "");
    const val = () => {
      if (i + 1 >= argv.length) throw new SetupError(`-${a} needs a value`);
      return argv[++i];
    };
    if (a === "dist") o.dist = val();
    else if (a === "chrome") o.chrome = val();
    else if (a === "inject") o.inject.push(parseInject(val()));
    else if (a === "keep") o.keep = true;
    else throw new SetupError(`unknown argument ${argv[i]}`);
  }
  return o;
}

function parseInject(v) {
  const i = v.indexOf(":");
  const kind = i < 0 ? v : v.slice(0, i);
  const url = i < 0 ? "" : v.slice(i + 1);
  const withURL = ["fetch", "tab", "preconnect", "script"];
  if (withURL.includes(kind) && url) return { kind, url };
  if (["inline", "eval"].includes(kind) && !url) return { kind };
  throw new SetupError(`bad -inject ${v}: want ${withURL.join("|")}:URL, inline or eval`);
}

// isLoopback reports whether a request URL stays on this machine. Schemes
// without a network fetch (data:, blob:, about:, chrome:) count as local.
function isLoopback(u) {
  let url;
  try {
    url = new URL(u);
  } catch {
    return false;
  }
  if (!["http:", "https:", "ws:", "wss:"].includes(url.protocol)) return true;
  return LOOPBACK.has(url.hostname);
}

function isProxyProbe(u) {
  try {
    return new URL(u).hostname === PROXY_PROBE_HOST;
  } catch {
    return false;
  }
}

function isKnownExtension(u) {
  try {
    const url = new URL(u);
    return url.hostname === EXTENSION_HOST && EXTENSION_PATH.test(url.pathname);
  } catch {
    return false;
  }
}

// denyAllProxy accepts proxy connections, records the request line and
// refuses it. Anything that reaches it tried to leave the machine.
function denyAllProxy(hits) {
  return new Promise((ok) => {
    const srv = createServer((sock) => {
      sock.once("data", (b) => {
        hits.push(b.toString("latin1").split("\r\n")[0]);
        sock.end("HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
      });
      sock.on("error", () => {});
    });
    srv.listen(0, "127.0.0.1", () => ok(srv));
  });
}

// proxyHost returns the host of a proxy request line:
// "CONNECT host:443 HTTP/1.1" or "GET http://host/path HTTP/1.1".
function proxyHost(line) {
  const target = line.split(" ")[1] || "";
  try {
    return new URL(target.includes("://") ? target : `http://${target}`).hostname;
  } catch {
    return "";
  }
}

// Recorder collects every network request and CSP report from all pages and
// workers and sorts them into allowed and offending.
class Recorder {
  constructor() {
    this.local = 0;
    this.api = 0;
    this.allowed = [];
    this.offending = [];
    this.violations = [];
    this.known = [];
    this.evalIssues = 0;
    this.evalConsole = 0;
    this.pageLoads = 1; // each load of the UI runs the zod eval probe once
    this.failedInstalls = [];
    this.inflight = new Map(); // session:requestId -> {url, type, at}
    this.failed = [];
  }

  // started, finished and failedReq track requests for the diagnostics.
  // data: and blob: URLs never reach the network and may never finish.
  started(key, type, url) {
    if (/^(data|blob):/.test(url)) return;
    this.inflight.set(key, { url, type, at: Date.now() });
  }

  // detached drops the open requests of a target that went away.
  detached(sessionId) {
    for (const key of this.inflight.keys()) if (key.startsWith(`${sessionId}:`)) this.inflight.delete(key);
  }

  finished(key) {
    this.inflight.delete(key);
  }

  failedReq(key, why) {
    const r = this.inflight.get(key);
    this.inflight.delete(key);
    if (!r) return;
    this.failed.push(`${r.type} ${r.url}: ${why}`);
    note("request-failed", `${r.type} ${r.url}: ${why}`);
  }

  // requestReport lists requests still open and those that failed.
  requestReport() {
    const now = Date.now();
    const open = [...this.inflight.values()].map((r) => `${((now - r.at) / 1000).toFixed(1)}s ${r.type} ${r.url}`);
    return `pending (${open.length}):\n${open.join("\n")}\n\nfailed (${this.failed.length}):\n${this.failed.join("\n")}\n`;
  }

  request(kind, url, method) {
    if (isProxyProbe(url)) return;
    if (isLoopback(url)) {
      this.local++;
      if (method === "POST" && new URL(url).pathname.startsWith("/api/")) this.api++;
    } else if (isKnownExtension(url)) this.allowed.push(url);
    else this.offending.push(`${kind} ${url}`);
  }

  csp(d) {
    const src = d.sourceCodeLocation?.url || "";
    const what =
      `${d.violatedDirective} blocked ${d.blockedURL || d.contentSecurityPolicyViolationType}` +
      (src ? ` at ${src}:${d.sourceCodeLocation.lineNumber}` : "");
    if (d.blockedURL && isKnownExtension(d.blockedURL)) {
      this.known.push(what);
    } else if (
      d.contentSecurityPolicyViolationType === "kEvalViolation" &&
      EVAL_PROBE_SOURCE.test(src) &&
      this.evalIssues++ < this.pageLoads
    ) {
      this.known.push(`${what} (zod eval probe)`);
    } else {
      this.violations.push(what);
    }
  }

  // logText catches CSP reports that arrive as console messages. A message
  // is known only when every URL in it is a known extension fetch, or when it
  // is one of the first eval refusals, one per page load (the zod probe,
  // also reported as an issue).
  logText(text) {
    // Duck-UI warns before its toast; the toast itself never reaches the log.
    if (FAILED_INSTALL.test(text)) this.failedInstalls.push(text.slice(0, 300));
    if (!/Refused to|Content Security Policy/.test(text)) return;
    const urls = text.match(/https?:\/\/[^\s'"]+/g) || [];
    if (urls.length > 0 && urls.every(isKnownExtension)) return;
    if (EVAL_PROBE_TEXT.test(text) && this.evalConsole++ < this.pageLoads) return;
    this.violations.push(`console: ${text.slice(0, 300)}`);
  }
}

async function attachAll(cdp, rec) {
  const pages = new Map(); // targetId -> sessionId
  cdp.on((method, p, sid) => {
    switch (method) {
      case "Target.attachedToTarget": {
        const s = p.sessionId;
        const type = p.targetInfo.type;
        if (type === "page") pages.set(p.targetInfo.targetId, s);
        const ignore = () => {};
        (async () => {
          await cdp.send("Network.enable", {}, s).catch(ignore);
          await cdp.send("Runtime.enable", {}, s).catch(ignore);
          await cdp.send("Log.enable", {}, s).catch(ignore);
          if (type === "page") {
            await cdp.send("Page.enable", {}, s).catch(ignore);
            await cdp.send("Audits.enable", {}, s).catch(ignore);
          }
          await cdp
            .send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: true, flatten: true }, s)
            .catch(ignore);
          await cdp.send("Runtime.runIfWaitingForDebugger", {}, s).catch(ignore);
        })();
        break;
      }
      case "Network.requestWillBeSent":
        rec.request(p.type || "request", p.request.url, p.request.method);
        rec.started(`${sid}:${p.requestId}`, p.type || "request", p.request.url);
        break;
      case "Target.detachedFromTarget":
        rec.detached(p.sessionId);
        break;
      case "Network.loadingFinished":
        rec.finished(`${sid}:${p.requestId}`);
        break;
      case "Network.loadingFailed":
        rec.failedReq(`${sid}:${p.requestId}`, p.blockedReason || p.corsErrorStatus?.corsError || p.errorText);
        break;
      case "Network.webSocketCreated":
        rec.request("websocket", p.url);
        break;
      case "Audits.issueAdded":
        if (p.issue.code === "ContentSecurityPolicyIssue") rec.csp(p.issue.details.contentSecurityPolicyIssueDetails);
        break;
      case "Log.entryAdded":
        rec.logText(p.entry.text);
        note(`log.${p.entry.level}`, `${p.entry.text}${p.entry.url ? ` (${p.entry.url})` : ""}`);
        break;
      case "Runtime.consoleAPICalled": {
        const text = p.args.map((a) => a.value ?? a.description ?? "").join(" ");
        rec.logText(text);
        note(`console.${p.type}`, text);
        break;
      }
      case "Runtime.exceptionThrown": {
        const d = p.exceptionDetails;
        note("exception", d.exception?.description || d.text);
        break;
      }
      case "Page.javascriptDialogOpening":
        // Duck-UI asks before unload; an open dialog blocks headless Chrome.
        cdp.send("Page.handleJavaScriptDialog", { accept: true }, sid).catch(() => {});
        break;
    }
  });
  await cdp.send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: true, flatten: true });
  return pages;
}

// UI drives Duck-UI through one page session and notes each click in the
// trace.
class UI extends Page {
  constructor(cdp, sid, rec) {
    super(cdp, sid, { trace: true });
    this.rec = rec;
  }

  click(at) {
    note("click", `(${Math.round(at[0])}, ${Math.round(at[1])}) on ${at[2] ?? "?"}`);
    return super.click(at);
  }

  // run opens link, the address with the token; url is the one without it.
  async run(link, url) {
    await this.checkClosed(url);
    // The operating system prefers dark: a fresh profile must still be light.
    await this.cdp.send(
      "Emulation.setEmulatedMedia",
      { features: [{ name: "prefers-color-scheme", value: "dark" }] },
      this.sid,
    );
    await this.cdp.send("Page.navigate", { url: link }, this.sid);
    await this.boot();
    const profileId = await this.checkProfiles();
    await this.checkSavedQueries(profileId, [SEEDED_QUERY]);
    // As if the user deleted it: the reload below must not bring it back.
    await this.deleteSavedQueries();
    await this.checkStartPage();
    await this.checkTheme("light", "a fresh browser");
    // A choice saved before a reload must survive it.
    await this.eval(`localStorage.setItem("vite-ui-theme", "dark")`);
    log("reloading");
    // The old page's workspace must not pass for the new one.
    await this.eval("window.metisCheckOldPage = true");
    this.rec.pageLoads++;
    await this.cdp.send("Page.reload", {}, this.sid);
    // While the old page goes away, CDP may refuse the evaluate: not loaded yet.
    const oldPage = () => this.eval("window.metisCheckOldPage === true").catch(() => true);
    for (const deadline = Date.now() + 30_000; await oldPage(); await sleep(100)) {
      if (Date.now() > deadline) throw new Error("UI: the page does not reload");
    }
    await this.boot();
    await this.checkSavedQueries(await this.checkProfiles(), []);
    await this.checkTheme("dark", "after a reload with dark saved");
    await this.eval(`localStorage.removeItem("vite-ui-theme")`);
    const card = `e.textContent.trim().startsWith("SQL query")`;
    const editor = `e.classList.contains("cm-content")`;
    await this.click(await this.waitFor("SQL query card", card, 30_000));
    await this.waitFor("SQL editor", editor, 60_000);
    // A click into the editor while it is still settling leaves it without
    // focus, and the typed text goes nowhere or lands late (seen on
    // windows_amd64 and linux_arm64). So: clear, type, and require exactly
    // the SQL in the editor; otherwise clear and type again.
    const want = norm(SQL);
    for (let attempt = 1; ; attempt++) {
      if (attempt > 5) throw new Error(`UI: the SQL editor takes no input (it holds ${JSON.stringify(await this.editorText())})`);
      if (attempt > 1) log(`typing again (attempt ${attempt}), editor held ${JSON.stringify(await this.editorText())}`);
      await this.click(await this.waitFor("SQL editor", editor, 60_000));
      await this.clearEditor();
      await this.type(SQL);
      let got;
      for (const deadline = Date.now() + 2_000; Date.now() < deadline; await sleep(250)) {
        if ((got = norm(await this.editorText())) === want) break;
      }
      if (got === want) break;
    }
    // The same may happen to the Run click. The query is harmless to repeat.
    // The result must come from DuckDB behind metis, not the in-browser
    // engine, so the Run click has to send a POST to /api/. Connection setup
    // sends some too: count only those from here on.
    const api = this.rec.api;
    for (let attempt = 1; attempt <= 3; attempt++) {
      log(`running ${SQL}${attempt > 1 ? ` (attempt ${attempt})` : ""}`);
      await this.click(await this.waitFor("Run button", `(e.title || "").startsWith("Run the selection")`, 10_000));
      for (const deadline = Date.now() + 20_000; Date.now() < deadline; await sleep(250)) {
        if ((await this.eval("document.body.innerText"))?.includes(MARKER)) {
          if (this.rec.api === api) throw new Error("UI: the query sent no POST to /api/, it did not reach metis");
          return;
        }
      }
    }
    throw new Error(`UI: query result ${MARKER} not shown`);
  }

  // boot waits until the UI shows the workspace on the metis connection.
  // The browser has no profile of its own, so Duck-UI's profile screen
  // means metis's first-run script did not create one.
  async boot() {
    const name = `e.placeholder === "Your name"`;
    const card = `e.textContent.trim().startsWith("SQL query")`;
    await this.waitFor("profile form or SQL card", `(${name}) || (${card})`, 60_000);
    if (await this.center(name)) throw new Error("UI: Duck-UI shows its profile screen; metis did not create the metis profile");
    log("waiting for the UI to boot");
    // Duck-UI shows its workspace as soon as the in-browser DuckDB is up,
    // on the WASM connection. Only then does it switch to the metis
    // connection, and while it connects it swaps the whole workspace for a
    // spinner and builds it again. A click that lands in that gap is lost
    // and no SQL tab opens (the windows_amd64 flake, #43); a query typed
    // before the switch runs in the browser, not in metis. So wait until
    // metis is the current connection: the switch is over by then.
    const conn = await this.eval(`window.env?.DUCK_UI_EXTERNAL_CONNECTION_NAME ?? ""`);
    if (!conn) throw new Error("UI: window.env has no DUCK_UI_EXTERNAL_CONNECTION_NAME, metis serve set no connection");
    const current = JSON.stringify(`Switch connection, current: ${conn}`);
    await this.waitFor(`${conn} connection`, `e.getAttribute("aria-label") === ${current}`, 120_000);
    log(`connected to ${conn}`);
    if (await this.eval(`location.href.includes("token")`)) throw new Error("UI: the token is still in the address bar");
  }

  // checkClosed fails unless the page at url, opened before the link, is
  // metis's text that asks for the link.
  async checkClosed(url) {
    await this.cdp.send("Page.navigate", { url }, this.sid);
    const want = "with the link metis serve printed in the terminal";
    let text;
    for (const deadline = Date.now() + 10_000; Date.now() < deadline; await sleep(100)) {
      text = await this.eval("document.body?.innerText");
      if (text?.includes(want)) {
        log("the address without the token asks for the link");
        return;
      }
    }
    throw new Error(`UI: ${url} without the token does not ask for the link, it shows ${JSON.stringify(text?.slice(0, 200))}`);
  }

  // checkProfiles fails unless Duck-UI's storage holds exactly one profile,
  // named metis, and returns its id.
  async checkProfiles() {
    const profiles = await this.storeRows("profiles");
    const names = profiles.map((p) => p.name);
    log(`profiles: ${JSON.stringify(names)}`);
    if (JSON.stringify(names) !== JSON.stringify(["metis"])) throw new Error(`UI: want one profile named metis, got ${JSON.stringify(names)}`);
    return profiles[0].id;
  }

  // checkSavedQueries fails unless Duck-UI's storage holds exactly the
  // saved queries want (name and text), all on the profile profileId.
  async checkSavedQueries(profileId, want) {
    const rows = await this.storeRows("saved_queries");
    const got = rows.map((q) => ({ name: q.name, sql_text: q.sql_text }));
    log(`saved queries: ${JSON.stringify(got.map((q) => q.name))}`);
    if (JSON.stringify(got) !== JSON.stringify(want)) throw new Error(`UI: want saved queries ${JSON.stringify(want)}, got ${JSON.stringify(got)}`);
    const foreign = rows.filter((q) => q.profile_id !== profileId);
    if (foreign.length) throw new Error(`UI: ${foreign.length} saved queries are not on the metis profile`);
  }

  // deleteSavedQueries empties Duck-UI's saved_queries store.
  async deleteSavedQueries() {
    await this.eval(`new Promise((resolve, reject) => {
      const open = indexedDB.open("duck-ui-persistence");
      open.onerror = () => reject(open.error);
      open.onsuccess = () => {
        const tx = open.result.transaction("saved_queries", "readwrite");
        tx.objectStore("saved_queries").clear();
        tx.onabort = () => { open.result.close(); reject(tx.error); };
        tx.oncomplete = () => { open.result.close(); resolve(); };
      };
    })`);
    log("deleted the saved queries");
  }

  // storeRows returns every row of the store name in Duck-UI's storage.
  async storeRows(name) {
    const rows = await this.eval(`new Promise((resolve, reject) => {
      const open = indexedDB.open("duck-ui-persistence");
      open.onerror = () => reject(open.error);
      open.onsuccess = () => {
        const all = open.result.transaction(${JSON.stringify(name)}).objectStore(${JSON.stringify(name)}).getAll();
        all.onerror = () => reject(all.error);
        all.onsuccess = () => { open.result.close(); resolve(all.result); };
      };
    })`);
    if (!Array.isArray(rows)) throw new Error(`UI: could not read the ${name} store`);
    return rows;
  }

  // checkStartPage fails unless the start page (the home tab) is trimmed
  // as ui.css hides it (#150): innerText leaves out what display: none
  // hides.
  async checkStartPage() {
    const text = await this.eval(`document.body.innerText`);
    const gone = [
      "Welcome", "DuckDB in your browser", "Share live", "Duck Brain", "Explore with examples",
      "Connect local DuckDB", "Try a dataset", "Resources", "More from the author",
    ];
    const kept = ["Quick start", "SQL query", "Notebook", "Dashboards"];
    const shown = gone.filter((t) => text.includes(t));
    if (shown.length) throw new Error(`UI: the start page still shows ${JSON.stringify(shown)}`);
    const lost = kept.filter((t) => !text.includes(t));
    if (lost.length) throw new Error(`UI: the start page lost ${JSON.stringify(lost)}`);
    if (!/(^|\s)v\d+\.\d+\.\d+/.test(text)) throw new Error("UI: the start page lost the version label");
    log("start page is trimmed");
  }

  // checkTheme fails unless the page uses the wanted theme (the dark class
  // on <html>), and, for dark, unless the choice is still saved.
  async checkTheme(want, when) {
    const dark = await this.eval(`document.documentElement.classList.contains("dark")`);
    const saved = await this.eval(`localStorage.getItem("vite-ui-theme")`);
    log(`theme ${when}: dark class ${dark}, saved ${JSON.stringify(saved)}`);
    if (dark !== (want === "dark")) throw new Error(`UI: ${when} the theme is not ${want} (dark class ${dark}, saved ${JSON.stringify(saved)})`);
    if (want === "dark" && saved !== "dark") throw new Error(`UI: ${when} the saved theme became ${JSON.stringify(saved)}`);
  }

  // notebook checks that Python cells are hidden (#73): a new notebook's
  // "add cell" menu shows no Python item, a click on a SQL cell's type badge
  // does not turn it into Python, and a Python cell (as in a notebook saved
  // before) shows metis's message when run instead of loading Pyodide from
  // a CDN. Throws on the first problem.
  async notebook() {
    log("opening a notebook");
    await this.click(await this.waitFor("New notebook button", `e.getAttribute("aria-label") === "New notebook"`, 10_000));
    const badge = `document.querySelector('button[title="Change cell type"]')`;
    await this.waitFor("cell type badge", `e.title === "Change cell type"`, 30_000);
    await this.click(await this.waitFor("Add cell menu", `e.getAttribute("aria-label") === "Add cell below"`, 10_000));
    await this.waitFor("SQL Cell menu item", `e.getAttribute("role") === "menuitem" && e.textContent.trim() === "SQL Cell"`, 10_000);
    const items = await this.eval(
      `[...document.querySelectorAll('[role="menu"] > [role="menuitem"]')].filter((e) => e.checkVisibility()).map((e) => e.textContent.trim())`,
    );
    log(`add cell menu shows: ${JSON.stringify(items)}`);
    if (!items?.includes("SQL Cell") || !items.includes("Markdown Cell")) throw new Error(`UI: add cell menu lacks SQL or Markdown: ${JSON.stringify(items)}`);
    if (items.some((t) => /python/i.test(t))) throw new Error(`UI: add cell menu shows a Python item: ${JSON.stringify(items)}`);
    await this.key("Escape", 27);
    for (const deadline = Date.now() + 5_000; await this.eval(`!!document.querySelector('[role="menu"]')`); await sleep(100)) {
      if (Date.now() > deadline) throw new Error("UI: the add cell menu does not close on Escape");
    }

    // A real click on the badge of the SQL cell must not change its type.
    const label = `${badge}?.getAttribute("aria-label") ?? ""`;
    await this.click(await this.waitFor("cell type badge", `e.title === "Change cell type"`, 10_000));
    await sleep(500);
    const after = await this.eval(label);
    if (!after.startsWith("Cell type sql.")) throw new Error(`UI: a click on the SQL cell type badge changed it: ${after}`);

    // A Python cell as an old notebook would have it: type some code, then
    // switch the type from the page (a script click ignores pointer-events).
    log("running a Python cell");
    const cellEditor = `e.classList.contains("cm-content") && !!e.closest(".group")?.querySelector('button[title="Change cell type"]')`;
    await this.click(await this.waitFor("notebook cell editor", cellEditor, 10_000));
    await this.type("1 + 1");
    await this.eval(`${badge}.click()`);
    for (const deadline = Date.now() + 5_000; !(await this.eval(label)).startsWith("Cell type python."); await sleep(100)) {
      if (Date.now() > deadline) throw new Error(`UI: the cell did not become Python: ${await this.eval(label)}`);
    }
    // The Run button shows on hover and toasts may cover it: click from the page.
    await this.waitFor("Run cell button", `e.getAttribute("aria-label") === "Run cell"`, 10_000);
    await this.eval(`document.querySelector('button[aria-label="Run cell"]').click()`);
    const want = "Python cells do not work in metis serve";
    for (const deadline = Date.now() + 30_000; Date.now() < deadline; await sleep(250)) {
      if ((await this.eval("document.body.innerText"))?.includes(want)) {
        log("Python cell shows the metis message");
        return;
      }
    }
    throw new Error(`UI: the Python cell does not show "${want}"`);
  }

  // key presses and releases one key, e.g. key("Escape", 27).
  async key(key, code) {
    for (const type of ["rawKeyDown", "keyUp"]) {
      await this.cdp.send("Input.dispatchKeyEvent", { type, key, code: key, windowsVirtualKeyCode: code }, this.sid);
    }
  }

  // hints returns non-loopback preconnect, dns-prefetch, prefetch and
  // preload links: the browser may act on them without a CDP request.
  async hints() {
    const links = await this.eval(
      `[...document.querySelectorAll("link[rel~=preconnect], link[rel~=dns-prefetch], link[rel~=prefetch], link[rel~=preload]")].map((l) => l.rel + " " + l.href)`,
    );
    return (links || []).filter((l) => !isLoopback(l.split(" ").pop()));
  }

  inject({ kind, url }) {
    const u = JSON.stringify(url);
    const code = {
      fetch: `fetch(${u}).catch(() => {})`,
      preconnect: `document.head.append(Object.assign(document.createElement("link"), { rel: "preconnect", href: ${u} }))`,
      script: `document.head.append(Object.assign(document.createElement("script"), { src: ${u} }))`,
      inline: `document.head.append(Object.assign(document.createElement("script"), { textContent: "window.injected = 1" }))`,
      eval: `setTimeout("window.injected = 1")`,
    }[kind];
    return this.eval(`${code}; 0`);
  }

  // diagnose saves what the page looks like into dir: a screenshot, the
  // DOM and some page state. Each part is best effort.
  async diagnose(dir) {
    const t = 10_000;
    await bestEffort("screenshot", async () => {
      const r = await this.cdp.send("Page.captureScreenshot", { format: "png" }, this.sid, t);
      writeFileSync(join(dir, "shot.png"), Buffer.from(r.data, "base64"));
    });
    await bestEffort("DOM", async () => {
      const dom = await this.eval(`document.documentElement.outerHTML.slice(0, 2_000_000)`, t);
      writeFileSync(join(dir, "dom.html"), dom ?? "(the page could not be read)\n");
    });
    await bestEffort("page state", async () => {
      const state = await this.eval(`(() => {
      const ls = {};
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i);
        ls[k] = localStorage.getItem(k).slice(0, 500);
      }
      return { href: location.href, readyState: document.readyState, title: document.title,
        crossOriginIsolated: self.crossOriginIsolated, localStorage: ls,
        text: document.body?.innerText.slice(0, 5000) };
    })()`, t);
      writeFileSync(join(dir, "state.json"), `${JSON.stringify(state ?? { error: "the page could not be read" }, null, 2)}\n`);
    });
  }
}

// bestEffort runs one diagnostics step; a failure is logged, not thrown.
async function bestEffort(what, fn) {
  try {
    await fn();
  } catch (e) {
    log(`diagnostics: no ${what}: ${e.message}`);
  }
}

// checkStop ends metis serve. On unix it expects exit code 0 after SIGTERM;
// on Windows the whole process tree is killed and TestWindowsShutdown in
// cmd/metis checks the clean shutdown instead.
async function checkStop(serve, failures) {
  const r = await stopServe(serve);
  if (r === "taskkill") {
    log("windows: serve killed with taskkill; clean shutdown is checked by TestWindowsShutdown");
  } else if (r === "timeout") {
    failures.push("metis serve did not stop within 15 s of SIGTERM");
  } else if (r.code !== 0 || r.signal) {
    failures.push(`metis serve exited with code ${r.code} signal ${r.signal} after SIGTERM, want 0`);
  }
}

// probePageProxy opens PROXY_PROBE_URL in the UI's browser context and
// waits until the page proxy sees it. It throws when it does not: then the
// check could not tell the UI's traffic from the browser's.
async function probePageProxy(cdp, browserContextId, pageHits) {
  const { targetId } = await cdp.send("Target.createTarget", { url: PROXY_PROBE_URL, browserContextId });
  try {
    for (const deadline = Date.now() + 15_000; Date.now() < deadline; await sleep(100)) {
      if (pageHits.some((h) => proxyHost(h) === PROXY_PROBE_HOST)) {
        log("the UI's browser context uses the page proxy");
        return;
      }
    }
  } finally {
    await cdp.send("Target.closeTarget", { targetId }).catch(() => {});
  }
  throw new SetupError(
    `the browser ignored the proxy of the UI's browser context: ${PROXY_PROBE_URL} did not reach the page proxy, so the UI's traffic cannot be told apart from the browser's`,
  );
}

// check runs serve, Chrome and the UI flow. It adds problems to failures
// and throws SetupError when it cannot get that far. It never cleans up.
async function check(opts, env, rec, proxyHits, failures) {
  log(`metis ${env.bin}`);
  log(`chrome ${env.chrome}`);
  // An empty folder, as for "metis" run anywhere: no sources.sql, an
  // in-memory database.
  mkdirSync(env.ws, { recursive: true });
  env.browserProxy = await denyAllProxy(proxyHits.browser);
  env.pageProxy = await denyAllProxy(proxyHits.page);
  env.serve = startServe(env.bin, env.ws);
  const url = await env.serve.waitURL(120_000);
  log(`serve ${url}`);

  env.browser = startChrome(env.chrome, env.profile, [
    `--proxy-server=http://127.0.0.1:${env.browserProxy.address().port}`,
    ...QUIET_CHROME,
  ]);
  env.cdp = await CDP.connect(await devtoolsURL(env.profile, env.browser.exited));
  const pages = await attachAll(env.cdp, rec);
  // The UI tab gets a browser context of its own with its own proxy, so
  // whatever the page, its frames and workers send leaves through the page
  // proxy, and the browser's own background traffic through the other one.
  // This tells them apart by origin, not by a list of hosts.
  const { browserContextId } = await env.cdp.send("Target.createBrowserContext", {
    proxyServer: `http://127.0.0.1:${env.pageProxy.address().port}`,
  });
  await probePageProxy(env.cdp, browserContextId, proxyHits.page);
  const ui = new UI(env.cdp, await newPage(env.cdp, pages, "about:blank", browserContextId), rec);
  try {
    await ui.run(env.serve.link, url);
    log("query result shown");
    await ui.notebook();
    log("opening a second tab without the token");
    rec.pageLoads++;
    await new UI(env.cdp, await newPage(env.cdp, pages, url, browserContextId), rec).boot();
  } catch (e) {
    failures.push(e.message);
    note("fail", e.message);
    opts.keep = true;
    log(`diagnostics in ${env.diag}`);
    await bestEffort("diag folder", async () => {
      mkdirSync(env.diag, { recursive: true });
      await ui.diagnose(env.diag);
      writeFileSync(join(env.diag, "requests.txt"), rec.requestReport());
    });
  }
  for (const inj of opts.inject) {
    log(`injecting ${inj.kind}${inj.url ? ` ${inj.url}` : ""}`);
    if (inj.kind === "tab") await newPage(env.cdp, pages, inj.url, browserContextId);
    else await ui.inject(inj);
  }
  await sleep(3000); // late requests
  for (const h of await ui.hints().catch(() => [])) failures.push(`resource hint to another host: ${h}`);
}

async function main() {
  const failures = [];
  // Request lines that reached the page proxy and the browser proxy.
  const proxyHits = { page: [], browser: [] };
  const rec = new Recorder();
  const env = {};
  let setupError = null;
  let opts = { keep: false };
  try {
    opts = parseArgs(process.argv.slice(2));
    if (typeof WebSocket === "undefined") throw new SetupError("needs Node 22 or newer (global WebSocket)");
    env.bin = findDist(opts.dist).bin;
    env.chrome = findChrome(opts.chrome);
    env.tmp = mkdtempSync(join(tmpdir(), "metis-offline-"));
    env.ws = join(env.tmp, "ws");
    env.profile = join(env.tmp, "chrome");
    env.diag = join(env.tmp, "diag");
    await check(opts, env, rec, proxyHits, failures);
  } catch (e) {
    setupError = e;
  } finally {
    // Cleanup always runs, whatever check got to.
    await stopChrome(env.cdp, env.browser);
    if (env.serve) {
      await checkStop(env.serve, failures);
      if (failures.length || setupError) console.log(`--- metis serve output\n${env.serve.output()}---`);
      if (env.diag && existsSync(env.diag)) await bestEffort("serve.log", () => writeFileSync(join(env.diag, "serve.log"), env.serve.output()));
    }
    env.browserProxy?.close();
    env.pageProxy?.close();
    if (env.diag && existsSync(env.diag)) await bestEffort("trace.txt", () => writeFileSync(join(env.diag, "trace.txt"), traceText()));
  }

  for (const r of rec.offending) failures.push(`outbound request: ${r}`);
  const notProbe = (h) => proxyHost(h) !== PROXY_PROBE_HOST;
  proxyHits.page = proxyHits.page.filter(notProbe);
  proxyHits.browser = proxyHits.browser.filter(notProbe);
  const profileBackground = proxyHits.page.filter((h) => PROFILE_BACKGROUND.has(proxyHost(h)));
  for (const h of proxyHits.page) {
    if (!PROFILE_BACKGROUND.has(proxyHost(h))) failures.push(`outbound request through the page proxy: ${h}`);
  }
  for (const v of rec.violations) failures.push(`CSP violation: ${v}`);
  for (const w of rec.failedInstalls) failures.push(`in-browser extension install failed: ${w}`);

  if (!setupError) {
    log(
      `${rec.local} local requests (${rec.api} POST /api/), ${rec.allowed.length} known extension fetches, ` +
        `${rec.known.length} known CSP reports, ${proxyHits.browser.length + profileBackground.length} browser background requests refused by the proxies`,
    );
    for (const k of rec.known) log(`  known: ${k}`);
    const hosts = [...new Set([...proxyHits.browser, ...profileBackground].map(proxyHost))].sort();
    if (hosts.length) log(`  browser background hosts: ${hosts.join(", ")}`);
  }
  if (env.tmp) {
    if (opts.keep) log(`kept ${env.tmp}`);
    else {
      const err = removeTemp(env.tmp);
      if (err) log(`warning: could not remove temp folder ${env.tmp} (${err.code}): ${err.message}`);
    }
  }
  if (failures.length) {
    console.log(`\nFAIL: ${failures.length} problem(s)`);
    for (const f of failures) console.log(`  - ${f}`);
  }
  if (setupError) {
    const prefix = setupError instanceof SetupError ? "" : "error: ";
    console.error(`check-offline-ui: ${prefix}${setupError.message}`);
    return 2;
  }
  if (failures.length) return 1;
  const stopped = process.platform === "win32" ? "serve killed (clean shutdown: TestWindowsShutdown)" : "serve stopped cleanly";
  console.log(`\nOK: no outbound request from the UI, ${stopped}`);
  return 0;
}

main().then((code) => process.exit(code));
