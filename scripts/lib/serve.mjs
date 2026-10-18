// Find a metis distribution and run `metis serve` from it.

import { execFileSync } from "node:child_process";
import { existsSync, readdirSync, statSync } from "node:fs";
import { arch } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { SetupError, start, withTimeout } from "./proc.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..", "..");

// The URL line serve prints, "ui  http://127.0.0.1:PORT/". The URL must
// end the line or be followed by white space.
const URL_LINE = /^ui\s+(http:\/\/127\.0\.0\.1:\d+\/)(?=\s|$)/m;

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

// startServe runs `metis serve -no-open` on workspace ws. output() is
// stdout and stderr in the order they came. The URL line is looked for in
// each stream on its own, so a chunk of one never splits a line of the
// other; only the last, unfinished line of each is kept for that, and
// nothing once the URL is found. url and readyAt are set as soon as the
// line is there.
export function startServe(bin, ws) {
  const { p, exited } = start(bin, ["serve", "-w", ws, "-no-open"], { stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  let found;
  const ready = new Promise((r) => (found = r));
  const s = { p, exited, url: null, readyAt: null, output: () => out };
  const watch = (stream) => {
    let tail = "";
    stream.on("data", (b) => {
      out += b;
      if (s.url) return;
      tail += b;
      const m = tail.match(URL_LINE);
      if (m) {
        s.url = m[1];
        s.readyAt = Date.now();
        found(s.url);
      }
      tail = s.url ? "" : tail.slice(tail.lastIndexOf("\n") + 1);
    });
  };
  watch(p.stdout);
  watch(p.stderr);
  // waitURL resolves with the URL; it throws when serve exits or timeout
  // ms pass first.
  s.waitURL = async (timeout) => {
    const r = await withTimeout(
      Promise.race([ready.then((url) => ({ url })), exited.then((gone) => ({ gone }))]),
      timeout,
    );
    if (r.url) return r.url;
    const why = r.gone?.error ? `: ${r.gone.error.message}` : "";
    throw new SetupError(`metis serve did not print its URL${why}\n${out}`);
  };
  return s;
}

// stopServe ends metis serve and returns how: "taskkill" on Windows, which
// has no SIGTERM, so the whole process tree (metis and duckdb) is killed;
// elsewhere the exit {code, signal} after SIGTERM, or "timeout" when serve
// did not stop within 15 s and got SIGKILL.
export async function stopServe(serve) {
  if (process.platform === "win32") {
    try {
      execFileSync("taskkill", ["/T", "/F", "/PID", String(serve.p.pid)], { stdio: "ignore" });
    } catch {
      // already gone
    }
    if ((await withTimeout(serve.exited, 15_000)) === "timeout") serve.p.kill("SIGKILL");
    return "taskkill";
  }
  serve.p.kill("SIGTERM");
  const r = await withTimeout(serve.exited, 15_000);
  if (r === "timeout") serve.p.kill("SIGKILL");
  return r;
}
