// Find and start headless Chrome with a DevTools endpoint.

import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { SetupError, sleep, start } from "./proc.mjs";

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

// startChrome starts headless Chrome on the profile folder with its
// background networking turned off. With proxyPort, every request that
// leaves the machine goes to the proxy on 127.0.0.1:proxyPort (loopback
// bypasses a proxy by default).
export function startChrome(chrome, profile, { proxyPort } = {}) {
  const args = [
    "--headless=new",
    `--user-data-dir=${profile}`,
    "--remote-debugging-port=0",
    ...(proxyPort ? [`--proxy-server=http://127.0.0.1:${proxyPort}`] : []),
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
  return start(chrome, args, { stdio: "ignore" });
}

// devtoolsURL waits for Chrome to write its DevTools endpoint into the
// profile. It gives up as soon as Chrome exits.
export async function devtoolsURL(profile, exited) {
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
