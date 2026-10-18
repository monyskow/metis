// Find, start and stop headless Chrome with a DevTools endpoint.

import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { SetupError, killTree, sleep, start, withTimeout } from "./proc.mjs";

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
// profile. A missing, locked or half written file counts as not written
// yet. It gives up as soon as Chrome exits.
export async function devtoolsURL(profile, exited) {
  const file = join(profile, "DevToolsActivePort");
  let gone = null;
  let lastError = null;
  exited.then((r) => (gone = r));
  for (const deadline = Date.now() + 30_000; Date.now() < deadline && !gone; await sleep(100)) {
    let text;
    try {
      text = readFileSync(file, "utf8");
    } catch (e) {
      if (!NOT_READY.has(e.code)) throw e;
      lastError = e.code;
      continue;
    }
    const [port, path] = text.split("\n").map((l) => l.trim());
    if (/^\d+$/.test(port) && path?.startsWith("/")) return `ws://127.0.0.1:${port}${path}`;
  }
  const last = lastError && lastError !== "ENOENT" ? ` (last read error: ${lastError})` : "";
  const why = gone?.error ? gone.error.message : gone ? `exited with code ${gone.code}` : `no DevToolsActivePort${last}`;
  throw new SetupError(`Chrome did not start: ${why}`);
}

// stopChrome asks Chrome to close over cdp (when connected) and closes the
// connection. On Windows it then ends the whole process tree right away:
// killing only chrome.exe, or letting it exit on its own, can leave
// renderer, GPU and utility processes running that keep the profile files
// locked. Elsewhere Chrome gets 10 s to exit before SIGKILL. Either way it
// waits for the exit, so the profile is free to remove, and warns when
// Chrome is still running. Either argument may be missing.
export async function stopChrome(cdp, browser) {
  if (cdp) await cdp.send("Browser.close").catch(() => {});
  cdp?.close();
  if (!browser) return;
  if (process.platform === "win32") killTree(browser.p);
  else {
    if ((await withTimeout(browser.exited, 10_000)) !== "timeout") return;
    browser.p.kill("SIGKILL");
  }
  if ((await withTimeout(browser.exited, 10_000)) === "timeout") {
    console.error(`warning: Chrome (pid ${browser.p.pid}) did not exit after it was killed`);
  }
}
