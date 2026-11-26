// Used by scripts/update-duckui-notices.sh, which copies it into the Duck-UI
// source tree as vite.inventory.config.ts. It is Duck-UI's vite.config.ts
// plus a plugin that records, per output chunk or asset, the module ids or
// source files it came from, for the main build and the worker builds. The
// plugin does not change the output, which the script checks against the
// release tarball.
import { writeFileSync } from "node:fs";
import base from "./vite.config.ts";

export default (env: any) => {
  const cfg = typeof base === "function" ? (base as any)(env) : base;
  const record = (tag: string) => ({
    name: "metis-inventory-" + tag,
    enforce: "post",
    generateBundle(_opts: any, bundle: any) {
      const all = ((globalThis as any).__metisInventory ??= {});
      for (const [file, item] of Object.entries<any>(bundle)) {
        all[tag + ":" + file] =
          item.type === "chunk" ? Object.keys(item.modules) : (item.originalFileNames ?? []);
      }
      writeFileSync(process.env.INVENTORY_OUT!, JSON.stringify(all, null, 1));
    },
  });
  cfg.plugins = [...(cfg.plugins ?? []), record("main")];
  const workerPlugins = cfg.worker?.plugins;
  cfg.worker = {
    ...(cfg.worker ?? {}),
    plugins: () => [
      ...(typeof workerPlugins === "function" ? workerPlugins() : (workerPlugins ?? [])),
      record("worker"),
    ],
  };
  return cfg;
};
