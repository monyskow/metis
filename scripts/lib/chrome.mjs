// Find, start and stop headless Chrome with a DevTools endpoint.

import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, rmSync, statSync } from "node:fs";
import { join } from "node:path";
import { SetupError, sleep, start, withTimeout } from "./proc.mjs";

export function findChrome(chrome) {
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

// startChrome starts headless Chrome on the profile folder. extra are more
// command line flags, added before the start page.
export function startChrome(chrome, profile, extra = []) {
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
    ...extra,
    "about:blank",
  ];
  // GitHub's Ubuntu runners block the user namespaces Chrome's sandbox needs.
  if (process.platform === "linux" && process.env.CI) args.unshift("--no-sandbox");
  return start(chrome, args, { stdio: "ignore" });
}

// Read errors that mean Chrome is still writing DevToolsActivePort: on
// Windows the file is locked (EBUSY, EPERM) while Chrome replaces it.
const NOT_READY = new Set(["ENOENT", "EBUSY", "EPERM", "EACCES"]);

// devtoolsURL waits for Chrome to write its DevTools endpoint into the
// profile. A locked or half written file counts as not written yet. It
// gives up as soon as Chrome exits.
export async function devtoolsURL(profile, exited) {
  const file = join(profile, "DevToolsActivePort");
  let gone = null;
  exited.then((r) => (gone = r));
  for (const deadline = Date.now() + 30_000; Date.now() < deadline && !gone; await sleep(100)) {
    if (!existsSync(file)) continue;
    let text;
    try {
      text = readFileSync(file, "utf8");
    } catch (e) {
      if (NOT_READY.has(e.code)) continue;
      throw e;
    }
    const [port, path] = text.split("\n").map((l) => l.trim());
    if (/^\d+$/.test(port) && path?.startsWith("/")) return `ws://127.0.0.1:${port}${path}`;
  }
  const why = gone?.error ? gone.error.message : gone ? `exited with code ${gone.code}` : "no DevToolsActivePort";
  throw new SetupError(`Chrome did not start: ${why}`);
}

// stopChrome asks Chrome to close over cdp (when connected), closes the
// connection and kills Chrome if it is still running 10 s later. It waits
// for the kill too, so the profile is free to remove. Either argument may
// be missing.
export async function stopChrome(cdp, browser) {
  if (cdp) await cdp.send("Browser.close").catch(() => {});
  cdp?.close();
  if (browser && (await withTimeout(browser.exited, 10_000)) === "timeout") {
    browser.p.kill("SIGKILL");
    await withTimeout(browser.exited, 5_000);
  }
}

// removeTemp removes a temp folder that holds a Chrome profile. On Windows
// Chrome's helper processes can keep profile files open for a moment after
// the browser exits, so rmSync retries on EBUSY and the like (about 5 s in
// all). It returns the error when the folder still cannot be removed: a
// leftover temp folder is worth a warning, not a failed run.
export function removeTemp(dir) {
  try {
    rmSync(dir, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
    return null;
  } catch (e) {
    return e;
  }
}
