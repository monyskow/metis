#!/usr/bin/env node
// Check that the metis UI makes no outbound request.
//
// Runs `metis serve -no-open` from a built distribution on a fresh workspace,
// drives the UI in headless Chrome over the DevTools protocol (load, create a
// profile, run a query, see the result), then stops serve with SIGTERM and
// expects a clean exit. Fails on:
//   - any request from a page or worker to a host other than 127.0.0.1,
//     localhost or [::1] (CDP Network events), except the known in-browser
//     fetch of the excel, ducklake and autocomplete WASM extensions from
//     extensions.duckdb.org, which the CSP blocks (autocomplete only when
//     the editor asks for completions in time, so not on every run);
//   - any <link rel=preconnect|dns-prefetch|prefetch|preload> to such a host
//     left in the page (these never show up as CDP requests);
//   - any connection to the deny-all proxy Chrome is pointed at (loopback
//     bypasses a proxy by default, so only outbound traffic reaches it),
//     except Chrome's own background traffic to the exact hosts in
//     CHROME_BACKGROUND, which it makes even on about:blank;
//   - any CSP violation, except those extension fetches and one eval report
//     from assets/store-*.js (zod tests `Function("")` inside try/catch and
//     falls back without eval).
//
// Needs Node 22+ (global WebSocket) and Chrome or Chromium. No npm packages.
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

import { spawn, execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { arch, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const LOOPBACK = new Set(["127.0.0.1", "localhost", "[::1]"]);
const EXTENSION_HOST = "extensions.duckdb.org";
const EXTENSION_PATH = /\/(excel|ducklake|autocomplete)\.duckdb_extension/;
// The one eval probe: zod's JIT check, bundled into the store chunk.
const EVAL_PROBE_SOURCE = /\/assets\/store-[\w-]+\.js$/;
const EVAL_PROBE_TEXT =
  /^(Refused to evaluate a string as JavaScript because 'unsafe-eval' is not an allowed source of script|Evaluating a string as JavaScript violates the following Content Security Policy directive because 'unsafe-eval' is not an allowed source of script)/;
// Hosts Chrome itself talked to on about:blank with every background
// networking flag below (time, update, sign-in, autofill, Android checkin),
// seen on osx_arm64 and ubuntu-latest. The proxy refuses them and the check
// only counts them. Exact names: anything else, fonts.googleapis.com and
// fonts.gstatic.com included, fails.
const CHROME_BACKGROUND = new Set([
  "accounts.google.com",
  "android.clients.google.com",
  "clients2.google.com",
  "content-autofill.googleapis.com",
  "update.googleapis.com",
  "www.google.com",
  "www.gstatic.com",
]);
const MARKER = "metis-offline-42";
const SQL = `SELECT 'metis-offline-' || (6 * 7) AS answer`;

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const norm = (s) => (s ?? "").replace(/\s+/g, " ").trim();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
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

class SetupError extends Error {}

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
  const bin = join(dist, process.platform === "win32" ? "metis.exe" : "metis");
  if (!existsSync(bin)) throw new SetupError(`no metis binary in ${dist}`);
  return bin;
}

function findChrome(chrome) {
  if (chrome) {
    if (!existsSync(chrome) || statSync(chrome).isDirectory()) throw new SetupError(`no Chrome at ${chrome}`);
    return chrome;
  }
  const paths = {
    darwin: [
      "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
      "/Applications/Chromium.app/Contents/MacOS/Chromium",
    ],
    win32: [
      `${process.env.PROGRAMFILES}\\Google\\Chrome\\Application\\chrome.exe`,
      `${process.env["PROGRAMFILES(X86)"]}\\Google\\Chrome\\Application\\chrome.exe`,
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

// start spawns a process; exited resolves with {code, signal, error}, also
// when the spawn itself fails.
function start(cmd, args, stdio) {
  const p = spawn(cmd, args, { stdio });
  const exited = new Promise((r) => {
    p.on("error", (error) => r({ code: null, signal: null, error }));
    p.on("exit", (code, signal) => r({ code, signal }));
  });
  return { p, exited };
}

function startServe(bin, ws) {
  const { p, exited } = start(bin, ["serve", "-w", ws, "-no-open"], ["ignore", "pipe", "pipe"]);
  let out = "";
  p.stdout.on("data", (b) => (out += b));
  p.stderr.on("data", (b) => (out += b));
  let gone = null;
  exited.then((r) => (gone = r));
  const url = (async () => {
    for (const deadline = Date.now() + 120_000; Date.now() < deadline && !gone; await sleep(200)) {
      const m = out.match(/^ui\s+(http:\/\/127\.0\.0\.1:\d+\/)/m);
      if (m) return m[1];
    }
    const why = gone?.error ? `: ${gone.error.message}` : "";
    throw new SetupError(`metis serve did not print its URL${why}\n${out}`);
  })();
  return { p, url, exited, output: () => out };
}

function startChrome(chrome, profile, proxyPort) {
  const args = [
    "--headless=new",
    `--user-data-dir=${profile}`,
    "--remote-debugging-port=0",
    `--proxy-server=http://127.0.0.1:${proxyPort}`,
    "--no-first-run",
    "--no-default-browser-check",
    "--disable-background-networking",
    "--disable-component-update",
    "--disable-default-apps",
    "--disable-domain-reliability",
    "--disable-sync",
    "--disable-client-side-phishing-detection",
    "--disable-component-extensions-with-background-pages",
    "--disable-extensions",
    "--disable-field-trial-config",
    "--disable-search-engine-choice-screen",
    "--metrics-recording-only",
    "--no-pings",
    "--no-service-autorun",
    "--password-store=basic",
    "--use-mock-keychain",
    "--disable-features=OptimizationHints,MediaRouter,Translate,AutofillServerCommunication,CertificateTransparencyComponentUpdater,InterestFeedContentSuggestions,PrivacySandboxSettings4,NetworkTimeServiceQuerying",
    "--window-size=1500,950",
    "about:blank",
  ];
  // GitHub's Ubuntu runners block the user namespaces Chrome's sandbox needs.
  if (process.platform === "linux" && process.env.CI) args.unshift("--no-sandbox");
  return start(chrome, args, "ignore");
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

// CDP is a minimal Chrome DevTools Protocol client over one browser
// connection with flattened sessions.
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

  close() {
    this.ws.close();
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
      this.evalIssues++ === 0
    ) {
      this.known.push(`${what} (zod eval probe)`);
    } else {
      this.violations.push(what);
    }
  }

  // logText catches CSP reports that arrive as console messages. A message
  // is known only when every URL in it is a known extension fetch, or when it
  // is the first eval refusal (the zod probe, also reported as an issue).
  logText(text) {
    if (!/Refused to|Content Security Policy/.test(text)) return;
    const urls = text.match(/https?:\/\/[^\s'"]+/g) || [];
    if (urls.length > 0 && urls.every(isKnownExtension)) return;
    if (EVAL_PROBE_TEXT.test(text) && this.evalConsole++ === 0) return;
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

async function newPage(cdp, pages, url) {
  const { targetId } = await cdp.send("Target.createTarget", { url });
  for (const deadline = Date.now() + 10_000; Date.now() < deadline; await sleep(50)) {
    if (pages.has(targetId)) return pages.get(targetId);
  }
  throw new SetupError("new tab did not attach");
}

// UI drives Duck-UI through one page session.
class UI {
  constructor(cdp, sid, rec) {
    this.cdp = cdp;
    this.sid = sid;
    this.rec = rec;
  }

  // eval returns the value of expr in the page; undefined when it throws.
  async eval(expr, timeout = 30_000) {
    const r = await this.cdp.send(
      "Runtime.evaluate",
      { expression: expr, awaitPromise: true, returnByValue: true },
      this.sid,
      timeout,
    );
    return r?.result?.value;
  }

  // center returns [x, y, what] for the middle of the last element matching
  // pred, or null. what describes the element at that point, for the trace;
  // it is read in the same evaluate, so the click follows right after.
  center(pred, sel = "button, a, [role=button], .cm-content, input") {
    return this.eval(`(() => {
      const el = [...document.querySelectorAll(${JSON.stringify(sel)})].findLast((e) => ${pred});
      if (!el) return null;
      el.scrollIntoView({ block: "center" });
      const b = el.getBoundingClientRect();
      const x = b.x + b.width / 2, y = b.y + b.height / 2;
      const at = document.elementFromPoint(x, y);
      const what = at ? at.tagName.toLowerCase() + " " + (at.textContent || "").trim().slice(0, 60) : "nothing";
      return [x, y, what];
    })()`);
  }

  async waitFor(what, pred, timeout) {
    for (const deadline = Date.now() + timeout; Date.now() < deadline; await sleep(250)) {
      const r = await this.center(pred);
      if (r) return r;
    }
    throw new Error(`UI: no ${what} after ${timeout / 1000} s`);
  }

  async click(at) {
    note("click", `(${Math.round(at[0])}, ${Math.round(at[1])}) on ${at[2] ?? "?"}`);
    for (const type of ["mousePressed", "mouseReleased"]) {
      await this.cdp.send(
        "Input.dispatchMouseEvent",
        { type, x: at[0], y: at[1], button: "left", clickCount: 1 },
        this.sid,
      );
    }
  }

  type(text) {
    return this.cdp.send("Input.insertText", { text }, this.sid);
  }

  // editorText is the text of the last CodeMirror editor on the page.
  editorText() {
    return this.eval(`[...document.querySelectorAll(".cm-content")].at(-1)?.innerText ?? ""`);
  }

  // clearEditor selects everything in the focused editor and deletes it.
  async clearEditor() {
    const keys = [
      { key: "a", code: "KeyA", windowsVirtualKeyCode: 65, commands: ["selectAll"] },
      { key: "Backspace", code: "Backspace", windowsVirtualKeyCode: 8, commands: ["deleteBackward"] },
    ];
    for (const k of keys) {
      await this.cdp.send("Input.dispatchKeyEvent", { type: "rawKeyDown", ...k }, this.sid);
      await this.cdp.send("Input.dispatchKeyEvent", { type: "keyUp", key: k.key, code: k.code, windowsVirtualKeyCode: k.windowsVirtualKeyCode }, this.sid);
    }
  }

  async run(url) {
    await this.cdp.send("Page.navigate", { url }, this.sid);
    const name = `e.placeholder === "Your name"`;
    const card = `e.textContent.trim().startsWith("SQL query")`;
    await this.waitFor("profile form or SQL card", `(${name}) || (${card})`, 60_000);
    const form = await this.center(name);
    if (form) {
      log("creating profile");
      await this.click(form);
      await this.type("metis");
      await this.click(await this.waitFor("Create profile button", `e.textContent.trim() === "Create profile"`, 10_000));
    }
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

function withTimeout(promise, ms) {
  return Promise.race([promise, sleep(ms).then(() => "timeout")]);
}

// stopServe ends metis serve. On unix it sends SIGTERM and expects exit code
// 0; Windows has no SIGTERM, so the whole process tree (metis and duckdb) is
// killed; TestWindowsShutdown in cmd/metis checks the clean shutdown there.
async function stopServe(serve, failures) {
  if (process.platform === "win32") {
    try {
      execFileSync("taskkill", ["/T", "/F", "/PID", String(serve.p.pid)], { stdio: "ignore" });
    } catch {
      // already gone
    }
    await withTimeout(serve.exited, 15_000);
    log("windows: serve killed with taskkill; clean shutdown is checked by TestWindowsShutdown");
    return;
  }
  serve.p.kill("SIGTERM");
  const r = await withTimeout(serve.exited, 15_000);
  if (r === "timeout") {
    serve.p.kill("SIGKILL");
    failures.push("metis serve did not stop within 15 s of SIGTERM");
  } else if (r.code !== 0 || r.signal) {
    failures.push(`metis serve exited with code ${r.code} signal ${r.signal} after SIGTERM, want 0`);
  }
}

// check runs serve, Chrome and the UI flow. It adds problems to failures
// and throws SetupError when it cannot get that far. It never cleans up.
async function check(opts, env, rec, proxyHits, failures) {
  log(`metis ${env.bin}`);
  log(`chrome ${env.chrome}`);
  try {
    execFileSync(env.bin, ["init", env.ws], { stdio: "ignore" });
  } catch (e) {
    throw new SetupError(`metis init: ${e.message}`);
  }
  env.proxy = await denyAllProxy(proxyHits);
  env.serve = startServe(env.bin, env.ws);
  const url = await env.serve.url;
  log(`serve ${url}`);

  env.browser = startChrome(env.chrome, env.profile, env.proxy.address().port);
  env.cdp = await CDP.connect(await devtoolsURL(env.profile, env.browser.exited));
  const pages = await attachAll(env.cdp, rec);
  const ui = new UI(env.cdp, await newPage(env.cdp, pages, "about:blank"), rec);
  try {
    await ui.run(url);
    log("query result shown");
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
    if (inj.kind === "tab") await newPage(env.cdp, pages, inj.url);
    else await ui.inject(inj);
  }
  await sleep(3000); // late requests
  for (const h of await ui.hints().catch(() => [])) failures.push(`resource hint to another host: ${h}`);
}

async function main() {
  const failures = [];
  const proxyHits = [];
  const rec = new Recorder();
  const env = {};
  let setupError = null;
  let opts = { keep: false };
  try {
    opts = parseArgs(process.argv.slice(2));
    if (typeof WebSocket === "undefined") throw new SetupError("needs Node 22 or newer (global WebSocket)");
    env.bin = findDist(opts.dist);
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
    if (env.cdp) await env.cdp.send("Browser.close").catch(() => {});
    env.cdp?.close();
    if (env.browser && (await withTimeout(env.browser.exited, 10_000)) === "timeout") env.browser.p.kill("SIGKILL");
    if (env.serve) {
      await stopServe(env.serve, failures);
      if (failures.length || setupError) console.log(`--- metis serve output\n${env.serve.output()}---`);
      if (env.diag && existsSync(env.diag)) await bestEffort("serve.log", () => writeFileSync(join(env.diag, "serve.log"), env.serve.output()));
    }
    env.proxy?.close();
    if (env.diag && existsSync(env.diag)) await bestEffort("trace.txt", () => writeFileSync(join(env.diag, "trace.txt"), traceText()));
  }

  for (const r of rec.offending) failures.push(`outbound request: ${r}`);
  const background = proxyHits.filter((h) => CHROME_BACKGROUND.has(proxyHost(h)));
  for (const h of proxyHits) {
    if (!CHROME_BACKGROUND.has(proxyHost(h))) failures.push(`outbound request through the proxy: ${h}`);
  }
  for (const v of rec.violations) failures.push(`CSP violation: ${v}`);

  if (!setupError) {
    log(
      `${rec.local} local requests (${rec.api} POST /api/), ${rec.allowed.length} known extension fetches, ` +
        `${rec.known.length} known CSP reports, ${background.length} Chrome background requests refused by the proxy`,
    );
    for (const k of rec.known) log(`  known: ${k}`);
  }
  if (env.tmp) {
    if (opts.keep) log(`kept ${env.tmp}`);
    else rmSync(env.tmp, { recursive: true, force: true });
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
