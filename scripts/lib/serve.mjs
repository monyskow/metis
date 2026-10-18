// Find a metis distribution and run `metis serve` from it.

import { existsSync, readdirSync, statSync } from "node:fs";
import { arch } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { SetupError, sleep, start } from "./proc.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..", "..");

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
// stdout and stderr in the order they came. The "ui http://..." line is
// looked for in stdout alone, so a chunk of stderr never splits it; url and
// readyAt are set as soon as it is there. waitURL resolves with the URL and
// throws when serve exits or the timeout passes first.
export function startServe(bin, ws) {
  const { p, exited } = start(bin, ["serve", "-w", ws, "-no-open"], { stdio: ["ignore", "pipe", "pipe"] });
  let out = "";
  let stdout = "";
  let gone = null;
  exited.then((r) => (gone = r));
  const s = {
    p,
    exited,
    url: null,
    readyAt: null,
    output: () => out,
    async waitURL(timeout) {
      for (const deadline = Date.now() + timeout; !s.url; await sleep(20)) {
        if (gone || Date.now() > deadline) {
          const why = gone?.error ? `: ${gone.error.message}` : "";
          throw new SetupError(`metis serve did not print its URL${why}\n${out}`);
        }
      }
      return s.url;
    },
  };
  p.stdout.on("data", (b) => {
    out += b;
    stdout += b;
    const m = !s.url && stdout.match(/^ui\s+(http:\/\/127\.0\.0\.1:\d+\/)\r?$/m);
    if (m) {
      s.url = m[1];
      s.readyAt = Date.now();
    }
  });
  p.stderr.on("data", (b) => (out += b));
  return s;
}
