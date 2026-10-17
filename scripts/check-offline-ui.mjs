#!/usr/bin/env node
// Check that the metis UI makes no outbound request.
//
// Runs `metis serve -no-open` from a built distribution on a fresh workspace,
// drives the UI in headless Chrome over the DevTools protocol (load, create a
// profile, run a query, see the result), then stops serve with SIGTERM and
// expects a clean exit. Fails on:
//   - any request from a page or worker to a host other than 127.0.0.1,
//     localhost or [::1] (CDP Network events), except the known in-browser
//     fetch of the excel and ducklake WASM extensions from
//     extensions.duckdb.org, which the CSP blocks;
//   - any connection to the deny-all proxy Chrome is pointed at (loopback
//     bypasses a proxy by default, so only outbound traffic reaches it),
//     except Chrome's own background traffic to Google service hosts, which
//     it makes even on about:blank. A page or worker request to those hosts
//     still fails through the CDP check above;
//   - any CSP violation, except those extension fetches and one eval probe
//     (zod tests `Function("")` inside try/catch and falls back without eval).
//
// Needs Node 22+ (global WebSocket) and Chrome or Chromium. No npm packages.
//
// Usage: node scripts/check-offline-ui.mjs [-dist DIR] [-chrome PATH] [-inject URL] [-keep]
//   -dist    distribution folder from scripts/build.sh (default: $METIS_HOME,
//            else the newest dist/metis-*)
//   -chrome  browser binary (default: $CHROME, else a well-known location)
//   -inject  test the check itself: also load URL in a tab and fetch it from
//            the UI page; the check must then fail
//   -keep    keep the temp folder (workspace, browser profile, screenshot)
// Exit codes: 0 ok, 1 the check failed, 2 setup error.

import { spawn, execFileSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const LOOPBACK = new Set(["127.0.0.1", "localhost", "[::1]"]);
const EXTENSION_HOST = "extensions.duckdb.org";
const EXTENSION_PATH = /\/(excel|ducklake)\.duckdb_extension/;
// Chrome itself talks to these (time, update, sign-in, autofill) whatever
// the page does; the proxy refuses it and the check only counts it.
const CHROME_SERVICES = /(^|\.)(google\.com|gstatic\.com|googleapis\.com|gvt1\.com|gvt2\.com)$/;
const MARKER = "metis-offline-42";
const SQL = `SELECT 'metis-offline-' || (6 * 7) AS answer`;

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const log = (...a) => console.log("check-offline-ui:", ...a);

class SetupError extends Error {}

function parseArgs(argv) {
  const o = { dist: process.env.METIS_HOME, chrome: process.env.CHROME, inject: "", keep: false };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i].replace(/^--?/, "");
    const val = () => {
      if (i + 1 >= argv.length) throw new SetupError(`-${a} needs a value`);
      return argv[++i];
    };
    if (a === "dist") o.dist = val();
    else if (a === "chrome") o.chrome = val();
    else if (a === "inject") o.inject = val();
    else if (a === "keep") o.keep = true;
    else throw new SetupError(`unknown argument ${argv[i]}`);
  }
  return o;
}

function findDist(dist) {
  if (!dist) {
    const root = join(repo, "dist");
    const dirs = existsSync(root)
      ? readdirSync(root).filter((d) => d.startsWith("metis-")).map((d) => join(root, d))
      : [];
    dirs.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
    dist = dirs[0];
    if (!dist) throw new SetupError("no distribution: run scripts/build.sh or pass -dist / METIS_HOME");
  }
  const bin = join(dist, process.platform === "win32" ? "metis.exe" : "metis");
  if (!existsSync(bin)) throw new SetupError(`no metis binary in ${dist}`);
  return bin;
}

function findChrome(chrome) {
  if (chrome) return chrome;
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

function startServe(bin, ws) {
  const p = spawn(bin, ["serve", "-w", ws, "-no-open"], { stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  p.stdout.on("data", (b) => (out += b));
  p.stderr.on("data", (b) => (out += b));
  const exited = new Promise((r) => p.on("exit", (code, signal) => r({ code, signal })));
  const url = (async () => {
    const deadline = Date.now() + 120_000;
    let done = false;
    exited.then(() => (done = true));
    while (Date.now() < deadline && !done) {
      const m = out.match(/^ui\s+(http:\/\/127\.0\.0\.1:\d+\/)/m);
      if (m) return m[1];
      await sleep(200);
    }
    throw new SetupError(`metis serve did not print its URL\n${out}`);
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
  const p = spawn(chrome, args, { stdio: "ignore" });
  const exited = new Promise((r) => p.on("exit", r));
  return { p, exited };
}

async function devtoolsURL(profile, exited) {
  const file = join(profile, "DevToolsActivePort");
  let gone = false;
  exited.then(() => (gone = true));
  for (const deadline = Date.now() + 30_000; Date.now() < deadline && !gone; await sleep(100)) {
    if (!existsSync(file)) continue;
    const [port, path] = readFileSync(file, "utf8").split("\n");
    if (port && path) return `ws://127.0.0.1:${port}${path}`;
  }
  throw new SetupError("Chrome did not start (no DevToolsActivePort)");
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
    this.knownCSP = [];
  }

  request(kind, url, method) {
    if (isLoopback(url)) {
      this.local++;
      if (method === "POST" && new URL(url).pathname.startsWith("/api/")) this.api++;
    } else if (isKnownExtension(url)) this.allowed.push(url);
    else this.offending.push(`${kind} ${url}`);
  }

  csp(d) {
    const what = `${d.violatedDirective} blocked ${d.blockedURL || d.contentSecurityPolicyViolationType}` +
      (d.sourceCodeLocation ? ` at ${d.sourceCodeLocation.url}:${d.sourceCodeLocation.lineNumber}` : "");
    if ((d.blockedURL && isKnownExtension(d.blockedURL)) || d.contentSecurityPolicyViolationType === "kEvalViolation") {
      this.knownCSP.push(what);
    } else {
      this.violations.push(what);
    }
  }

  // logText catches CSP reports that arrive only as console messages.
  logText(text) {
    if (!/Refused to|Content Security Policy/.test(text)) return;
    const urls = text.match(/https?:\/\/[^\s'"]+/g) || [];
    const known = urls.some(isKnownExtension) || /unsafe-eval|Evaluating a string as JavaScript/.test(text);
    if (!known) this.violations.push(`console: ${text.slice(0, 300)}`);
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
        break;
      case "Network.webSocketCreated":
        rec.request("websocket", p.url);
        break;
      case "Audits.issueAdded":
        if (p.issue.code === "ContentSecurityPolicyIssue") rec.csp(p.issue.details.contentSecurityPolicyIssueDetails);
        break;
      case "Log.entryAdded":
        rec.logText(p.entry.text + (p.entry.url ? ` ${p.entry.url}` : ""));
        break;
      case "Runtime.consoleAPICalled":
        rec.logText(p.args.map((a) => a.value ?? a.description ?? "").join(" "));
        break;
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
  constructor(cdp, sid) {
    this.cdp = cdp;
    this.sid = sid;
  }

  async eval(expr) {
    const r = await this.cdp.send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true }, this.sid);
    return r?.result?.value;
  }

  // center returns the middle of the last element matching pred, or null.
  center(pred, sel = "button, a, [role=button], .cm-content, input") {
    return this.eval(`(() => {
      const el = [...document.querySelectorAll(${JSON.stringify(sel)})].findLast((e) => ${pred});
      if (!el) return null;
      el.scrollIntoView({ block: "center" });
      const b = el.getBoundingClientRect();
      return [b.x + b.width / 2, b.y + b.height / 2];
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
    for (const type of ["mousePressed", "mouseReleased"]) {
      await this.cdp.send("Input.dispatchMouseEvent", { type, x: at[0], y: at[1], button: "left", clickCount: 1 }, this.sid);
    }
  }

  type(text) {
    return this.cdp.send("Input.insertText", { text }, this.sid);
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
    await this.click(await this.waitFor("SQL query card", card, 120_000));
    await this.click(await this.waitFor("SQL editor", `e.classList.contains("cm-content")`, 30_000));
    await this.type(SQL);
    log(`running ${SQL}`);
    await this.click(await this.waitFor("Run button", `(e.title || "").startsWith("Run the selection")`, 10_000));
    for (const deadline = Date.now() + 60_000; Date.now() < deadline; await sleep(250)) {
      if ((await this.eval("document.body.innerText"))?.includes(MARKER)) return;
    }
    throw new Error(`UI: query result ${MARKER} not shown`);
  }

  async screenshot(file) {
    const r = await this.cdp.send("Page.captureScreenshot", { format: "png" }, this.sid).catch(() => null);
    if (r) writeFileSync(file, Buffer.from(r.data, "base64"));
  }
}

async function withTimeout(promise, ms) {
  return Promise.race([promise, sleep(ms).then(() => "timeout")]);
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  if (typeof WebSocket === "undefined") throw new SetupError("needs Node 22 or newer (global WebSocket)");
  const bin = findDist(opts.dist);
  const chrome = findChrome(opts.chrome);
  const tmp = mkdtempSync(join(tmpdir(), "metis-offline-"));
  const ws = join(tmp, "ws");
  const profile = join(tmp, "chrome");
  const failures = [];
  let serve, browser, proxy;
  const proxyHits = [];
  const rec = new Recorder();
  try {
    log(`metis ${bin}`);
    log(`chrome ${chrome}`);
    execFileSync(bin, ["init", ws], { stdio: "ignore" });
    proxy = await denyAllProxy(proxyHits);
    serve = startServe(bin, ws);
    const url = await serve.url;
    log(`serve ${url}`);

    browser = startChrome(chrome, profile, proxy.address().port);
    const cdp = await CDP.connect(await devtoolsURL(profile, browser.exited));
    const pages = await attachAll(cdp, rec);
    const ui = new UI(cdp, await newPage(cdp, pages, "about:blank"));
    try {
      await ui.run(url);
      log("query result shown");
      // The result must come from DuckDB behind metis, not the in-browser engine.
      if (rec.api === 0) failures.push("UI: no POST to /api/, the query did not reach metis");
    } catch (e) {
      failures.push(e.message);
      await ui.screenshot(join(tmp, "shot.png"));
      opts.keep = true;
    }
    if (opts.inject) {
      log(`injecting a request to ${opts.inject}`);
      await ui.eval(`fetch(${JSON.stringify(opts.inject)}).catch(() => {}); 0`);
      await newPage(cdp, pages, opts.inject);
    }
    await sleep(3000); // late requests
    await cdp.send("Browser.close").catch(() => {});
  } finally {
    if (browser) {
      if ((await withTimeout(browser.exited, 10_000)) === "timeout") browser.p.kill("SIGKILL");
    }
    if (serve) {
      serve.p.kill("SIGTERM");
      const r = await withTimeout(serve.exited, 15_000);
      if (r === "timeout") {
        serve.p.kill("SIGKILL");
        failures.push("metis serve did not stop within 15 s of SIGTERM");
      } else if (process.platform !== "win32" && (r.code !== 0 || r.signal)) {
        // Windows has no SIGTERM: kill ends the process hard.
        failures.push(`metis serve exited with code ${r.code} signal ${r.signal} after SIGTERM, want 0`);
      }
      if (failures.length) console.log(`--- metis serve output\n${serve.output()}---`);
    }
    proxy?.close();
  }

  for (const r of rec.offending) failures.push(`outbound request: ${r}`);
  const chromeNoise = proxyHits.filter((h) => CHROME_SERVICES.test(proxyHost(h)));
  for (const h of proxyHits) {
    if (!CHROME_SERVICES.test(proxyHost(h))) failures.push(`outbound request through the proxy: ${h}`);
  }
  for (const v of rec.violations) failures.push(`CSP violation: ${v}`);

  log(
    `${rec.local} local requests (${rec.api} POST /api/), ${rec.allowed.length} known extension fetches, ` +
      `${rec.knownCSP.length} known CSP reports, ` +
      `${chromeNoise.length} Chrome background requests refused by the proxy`,
  );
  for (const k of rec.knownCSP) log(`  known: ${k}`);
  if (opts.keep) log(`kept ${tmp}`);
  else rmSync(tmp, { recursive: true, force: true });
  if (failures.length) {
    console.log(`\nFAIL: ${failures.length} problem(s)`);
    for (const f of failures) console.log(`  - ${f}`);
    return 1;
  }
  console.log("\nOK: no outbound request from the UI, serve stopped cleanly");
  return 0;
}

main().then(
  (code) => process.exit(code),
  (e) => {
    console.error(`check-offline-ui: ${e instanceof SetupError ? "" : "error: "}${e.message}`);
    process.exit(2);
  },
);
