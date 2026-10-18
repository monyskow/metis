// Process helpers shared by the scripts in scripts/.

import { spawn } from "node:child_process";

// SetupError is a problem with the setup (arguments, binaries, a process
// that does not start), not with what the script checks or measures.
export class SetupError extends Error {}

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// start spawns a process; exited resolves with {code, signal, error}, also
// when the spawn itself fails.
export function start(cmd, args, opts) {
  const p = spawn(cmd, args, opts);
  const exited = new Promise((r) => {
    p.on("error", (error) => r({ code: null, signal: null, error }));
    p.on("exit", (code, signal) => r({ code, signal }));
  });
  return { p, exited };
}
