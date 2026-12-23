// Find a metis distribution and run `metis serve` from it.

import { existsSync, readdirSync, statSync } from "node:fs";
import { arch } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { SetupError, killTree, start, withTimeout } from "./proc.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..", "..");

// The link serve prints, "ui  http://127.0.0.1:PORT/?token=TOKEN". The line
// must be complete: a chunk of output may end inside the token.
const LINK_LINE = /^ui\s+((http:\/\/127\.0\.0\.1:\d+\/)\?token=[0-9a-f]+)\s*\n/m;

export function hostPlatform() {
  const os = { darwin: "osx", linux: "linux", win32: "windows" }[process.platform];
  const a = { arm64: "arm64", x64: "amd64" }[arch()];
  return `${os}_${a}`;
}

// findDist returns the distribution folder (default: the newest
// dist/metis-*-<host platform>), its metis binary and its duckdb binary.
export function findDist(dist) {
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

// startServe runs `metis serve -w ws -no-open`, plus the serve flags in
// extra (for example ["-db", file]), from the current folder. output() is
// stdout and stderr in the order they came. The link line is looked for in
// each stream on its own, so a chunk of one never splits a line of the
// other; only the last, unfinished line of each is kept for that, and
// nothing once the link is found. link (what a browser opens), url (the same
// without the token) and readyAt are set as soon as the line is there.
export function startServe(bin, ws, extra = []) {
  const { p, exited } = start(bin, ["serve", "-w", ws, "-no-open", ...extra], { stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  let found;
  const ready = new Promise((r) => (found = r));
  const s = { p, exited, link: null, url: null, readyAt: null, output: () => out };
  const watch = (stream) => {
    let tail = "";
    stream.on("data", (b) => {
      out += b;
      if (s.url) return;
      tail += b;
      const m = tail.match(LINK_LINE);
      if (m) {
        s.link = m[1];
        s.url = m[2];
        s.readyAt = Date.now();
        found(s.url);
      }
      tail = s.url ? "" : tail.slice(tail.lastIndexOf("\n") + 1);
    });
  };
  watch(p.stdout);
  watch(p.stderr);
  // waitURL resolves with url; it throws when serve exits or timeout
  // ms pass first.
  s.waitURL = async (timeout) => {
    const r = await withTimeout(
      Promise.race([ready.then((url) => ({ url })), exited.then((gone) => ({ gone }))]),
      timeout,
    );
    if (r.url) return r.url;
    const why = r.gone?.error ? `: ${r.gone.error.message}` : "";
    throw new SetupError(`metis serve did not print its link${why}\n${out}`);
  };
  return s;
}

// openLink opens the link of a serve, as the browser does, and returns the
// Cookie header that the requests after it need.
export async function openLink(link) {
  const r = await fetch(link, { redirect: "manual", signal: AbortSignal.timeout(30_000) });
  const cookie = r.headers.get("set-cookie")?.split(";")[0];
  if (r.status !== 303 || !cookie) throw new SetupError(`the link of metis serve set no cookie (HTTP ${r.status})`);
  return cookie;
}

// uiKey returns the UI key of the serve at url, from the env.js it hands
// the browser that has cookie (see openLink). The key is new on every start
// and stored nowhere.
export async function uiKey(url, cookie) {
  const r = await fetch(`${url}env.js`, { headers: { cookie }, signal: AbortSignal.timeout(30_000) });
  const m = (await r.text()).match(/"DUCK_UI_EXTERNAL_API_KEY":\s*"([^"]+)"/);
  if (r.status !== 200 || !m) throw new SetupError(`no UI key in ${url}env.js (HTTP ${r.status})`);
  return m[1];
}

// stopServe ends metis serve and returns how: "taskkill" on Windows, which
// has no SIGTERM, so the whole process tree (metis and duckdb) is killed;
// elsewhere the exit {code, signal} after SIGTERM, or "timeout" when serve
// did not stop within 15 s and got SIGKILL.
export async function stopServe(serve) {
  if (process.platform === "win32") {
    killTree(serve.p);
    if ((await withTimeout(serve.exited, 15_000)) === "timeout") serve.p.kill("SIGKILL");
    return "taskkill";
  }
  serve.p.kill("SIGTERM");
  const r = await withTimeout(serve.exited, 15_000);
  if (r === "timeout") serve.p.kill("SIGKILL");
  return r;
}
