// Used by scripts/update-duckui-notices.sh. Reads the module inventory of
// a Duck-UI build (scripts/lib/duckui-vite-inventory.ts) and the reviewed
// notices/duck-ui/manual.list, checks that every shipped file and every
// npm package in the bundle is accounted for, and prints the notices list
// before expansion:
//   <file> <url>[!<member>] <component>|<licence>|<shipped in>
// A member "*" stands for the licence files at the top of the tarball and
// makes <file> a prefix (the script expands it).
//
// Usage: node duckui-inventory.mjs <source-dir> <inventory.json> <dist-dir> <manual.list>
//
// manual.list holds entries in the format above and these directives:
//   !version <package> <version>  the build must use this version
//   !contains <glob> <text>       every dist file matching <glob> contains <text>
//   !file <glob> <reason>         dist files the module inventory does not explain
//   !builtin <module id> <reason> module ids outside node_modules and Duck-UI's
//                                 own sources (bundler runtime, virtual modules)
//   !covered <package> <reason>   a bundled package whose texts the manual
//                                 entries give instead of its npm tarball
//   !nested <package> <reason>    a package inside a prebuilt bundle whose texts
//                                 come from elsewhere, at any version (a manual
//                                 entry from the npm registry covers its version)
//   !nomap <package> <reason>     the package names sourcemaps it does not ship
//   !licence <package> <text>     the licence column for a package
//   !drop <file>                  an expanded licence file not to print
//   !lock <package> <url>         package-lock.json of a prebuilt package, for
//                                 the versions of what its sourcemaps show
// Lines starting with "#" are comments.
import { existsSync, readFileSync, readdirSync, realpathSync, statSync } from "node:fs";
import { dirname, join, relative } from "node:path";

const [srcArg, inventoryPath, distDir, manualPath] = process.argv.slice(2);
if (!manualPath) {
  console.error("usage: duckui-inventory.mjs <source-dir> <inventory.json> <dist-dir> <manual.list>");
  process.exit(2);
}
// Vite reports real paths (on macOS /private/var/..., not /var/...).
const srcDir = realpathSync(srcArg);
const errors = [];
const fail = (msg) => errors.push(msg);

// Files metis removes from the bundle (scripts/build.sh: the mvp wasm and
// worker, not the small stubs that point at them).
const dropped = (out) => {
  if (!/(^|\/)duckdb-(browser-)?mvp[-.]/.test(out)) return false;
  const p = join(distDir, out);
  return out.endsWith(".wasm") || (existsSync(p) && statSync(p).size >= 1024);
};

const globRe = (g) =>
  new RegExp("^" + g.replace(/[.+^${}()|[\]\\]/g, "\\$&").replace(/\*/g, "[^/]*") + "$");

// manual.list
const manual = { version: [], contains: [], file: [], builtin: new Map(), covered: new Set(),
  nested: new Set(), nestedVersions: new Map(), nomap: new Set(), licence: new Map(), drop: new Set(),
  lock: new Map(), entries: [] };
for (const raw of readFileSync(manualPath, "utf8").split("\n")) {
  const line = raw.trim();
  if (!line || line.startsWith("#")) continue;
  if (!line.startsWith("!")) {
    manual.entries.push(line);
    continue;
  }
  const [dir, a, ...rest] = line.split(/\s+/);
  const b = rest.join(" ");
  switch (dir) {
    case "!version": manual.version.push([a, b]); break;
    case "!contains": manual.contains.push([a, b]); break;
    case "!file": manual.file.push(globRe(a)); break;
    case "!builtin": manual.builtin.set(a, b); break;
    case "!covered": manual.covered.add(a); break;
    case "!nested": manual.nested.add(a); break;
    case "!nomap": manual.nomap.add(a); break;
    case "!licence": manual.licence.set(a, b); break;
    case "!drop": manual.drop.add(a); break;
    case "!lock": manual.lock.set(a, b); break;
    default: fail(`${manualPath}: unknown directive ${dir}`);
  }
}
// Packages the manual entries take from the npm registry cover nested ones
// at that version.
for (const e of manual.entries) {
  const m = e.split(/\s+/)[1]?.match(/^https:\/\/registry\.npmjs\.org\/(.+?)\/-\/.+?-(\d[^/]*)\.tgz(!|$)/);
  if (!m) continue;
  if (!manual.nestedVersions.has(m[1])) manual.nestedVersions.set(m[1], new Set());
  manual.nestedVersions.get(m[1]).add(m[2]);
}

const pkgName = (segs) => (segs[0].startsWith("@") ? segs.slice(0, 2).join("/") : segs[0]);
// "assets/codemirror-AbCd1234.js" -> "assets/codemirror-*.js"
const shownOut = (out) => out.replace(/^[a-z]+:/, "").replace(/-[A-Za-z0-9_-]{8}\./, "-*.");
const readJSON = (p) => JSON.parse(readFileSync(p, "utf8"));
const licenceOf = (pj) =>
  typeof pj.license === "string" ? pj.license
    : pj.license?.type ?? pj.licenses?.map((l) => l.type ?? l).join(" OR ") ?? "unknown";

// The sourcemap of a module file: the one its sourceMappingURL names
// (inline or a file), else <file>.map, else none. A named map that is
// missing or broken fails unless the package has a !nomap line.
const maps = new Map();
function sourceMap(file, pkg) {
  if (maps.has(file)) return maps.get(file);
  let map = null;
  if (/\.[cm]?js$/.test(file) && existsSync(file)) {
    const ref = [...readFileSync(file, "utf8").matchAll(/^\/\/[#@] sourceMappingURL=(\S+)\s*$/gm)].at(-1)?.[1];
    let text = null;
    if (ref?.startsWith("data:")) {
      text = Buffer.from(ref.slice(ref.indexOf(",") + 1), ref.includes(";base64,") ? "base64" : "utf8").toString();
    } else if (ref && existsSync(join(dirname(file), ref))) {
      text = readFileSync(join(dirname(file), ref), "utf8");
    } else if (ref && !manual.nomap.has(pkg)) {
      fail(`${relative(srcDir, file)} names the sourcemap ${ref}, which ${pkg} does not ship: add a !nomap line if it has no bundled packages`);
    } else if (!ref && existsSync(file + ".map")) {
      text = readFileSync(file + ".map", "utf8");
    }
    if (text !== null) {
      try {
        map = JSON.parse(text);
      } catch {
        fail(`the sourcemap of ${relative(srcDir, file)} is not valid JSON, so the packages bundled in it are not known`);
      }
    }
  }
  maps.set(file, map);
  return map;
}

// The module inventory: packages, their outputs, and the nested packages
// the sourcemaps of their files show.
const inventory = readJSON(inventoryPath);
const pkgs = new Map(); // "<name>@<version>" -> {name, version, licence, outs:Set}
const dirKey = new Map(); // package dir -> "<name>@<version>"
const nested = new Map(); // "<pkg key> <chain>" -> {pkg, chain:[names], outs:Set}
const outs = new Set();
// A worker is an asset without modules in the main build and a chunk in
// the worker build; either build listing modules for a file explains it.
const withModules = new Set(
  Object.entries(inventory).filter(([, ids]) => ids.length).map(([o]) => o.replace(/^[a-z]+:/, "")));
for (const [out, ids] of Object.entries(inventory)) {
  const outFile = out.replace(/^[a-z]+:/, "");
  outs.add(outFile);
  if (dropped(outFile)) continue;
  if (ids.length === 0 && !withModules.has(outFile) && !manual.file.some((re) => re.test(outFile))) {
    fail(`${outFile} comes from no module or source file: add a !file line saying what it is`);
  }
  for (let id of ids) {
    // "?url" (and "?worker&url") imports put only the URL of a file in this
    // output; the file is an output of its own.
    const urlOnly = /\?(.*&)?url(&|$)/.test(id);
    id = id.replace(/^\0/, "").replace(/\?.*$/, "");
    const rel = id.startsWith("/") ? relative(srcDir, id) : id;
    const i = rel.lastIndexOf("node_modules/");
    if (i < 0) {
      if (/^(src|public)\//.test(rel) || rel === "index.html") continue;
      if (!manual.builtin.has(id) && !manual.builtin.has(rel)) {
        fail(`module ${id} in ${outFile} is neither in node_modules nor Duck-UI's own: add a !builtin line with its licence entry`);
      }
      continue;
    }
    const segs = rel.slice(i + "node_modules/".length).split("/");
    const name = pkgName(segs);
    const dir = join(srcDir, rel.slice(0, i), "node_modules", name);
    if (!dirKey.has(dir)) {
      const pj = readJSON(join(dir, "package.json"));
      const key = name + "@" + pj.version;
      dirKey.set(dir, key);
      if (!pkgs.has(key)) pkgs.set(key, { name, version: pj.version, licence: licenceOf(pj), outs: new Set() });
    }
    const pkg = dirKey.get(dir);
    pkgs.get(pkg).outs.add(shownOut(out));
    const map = urlOnly ? null : sourceMap(join(srcDir, rel), name);
    for (const s of map?.sources ?? []) {
      let chain;
      if (s.includes("node_modules/")) {
        chain = [...s.matchAll(/node_modules\/((?:@[^/]+\/)?[^/]+)/g)].map((m) => m[1]);
      } else {
        // duckdb-wasm style: "../../<package>/..." next to "../src/...".
        const m = s.match(/^(?:\.\.\/){2,}((?:@[^/]+\/)?[^/.][^/]*)\//);
        if (!m || ["src", "lib", "dist"].includes(m[1])) continue;
        chain = [m[1]];
      }
      if (chain.at(-1) === name) continue;
      const key = pkg + " " + chain.join(">");
      if (!nested.has(key)) nested.set(key, { pkg, chain, outs: new Set() });
      nested.get(key).outs.add(shownOut(out));
    }
  }
}

// Every file in dist must come from the module inventory or a !file line.
const walk = (d) =>
  readdirSync(d).flatMap((f) => {
    const p = join(d, f);
    return statSync(p).isDirectory() ? walk(p) : [relative(distDir, p)];
  });
const distFiles = walk(distDir);
for (const f of distFiles) {
  if (!outs.has(f) && !manual.file.some((re) => re.test(f))) {
    fail(`dist/${f} is not in the module inventory: add a !file line (and an entry if it is third-party)`);
  }
}
for (const [glob, text] of manual.contains) {
  const re = globRe(glob);
  const hits = distFiles.filter((f) => re.test(f));
  if (hits.length === 0) fail(`!contains ${glob}: no such file in dist`);
  for (const f of hits) {
    if (!readFileSync(join(distDir, f)).includes(text)) fail(`dist/${f} does not contain '${text}': review the entries for it in ${manualPath}`);
  }
}
for (const [name, want] of manual.version) {
  const p = join(srcDir, "node_modules", name, "package.json");
  const got = existsSync(p) ? readJSON(p).version : "not installed";
  if (got !== want) fail(`${name} is ${got}, ${manualPath} has !version ${name} ${want}: review its entries`);
}

// "@scope/name" becomes "scope+name": npm names have no "+", so two
// packages cannot get the same file name.
const slug = (name, version) => name.replace(/^@/, "").replace(/\//g, "+") + "-" + version;
const tarball = (name, version) =>
  `https://registry.npmjs.org/${name}/-/${name.split("/").pop()}-${version}.tgz`;
const lines = [];
const emitted = new Set();

for (const key of [...pkgs.keys()].sort()) {
  const p = pkgs.get(key);
  const name = p.name;
  if (manual.covered.has(name)) continue;
  const lic = manual.licence.get(name) ?? p.licence;
  const where = "Duck-UI " + [...p.outs].sort().join(", ");
  lines.push(`${slug(name, p.version)} ${tarball(name, p.version)}!* ${name} ${p.version}|${lic}|${where}`);
  emitted.add(name + "@" + p.version);
}

const locks = new Map();
for (const [pkg, url] of manual.lock) {
  const r = await fetch(url);
  if (!r.ok) {
    fail(`!lock ${pkg}: ${url} returned ${r.status}`);
    continue;
  }
  locks.set(pkg, (await r.json()).packages ?? {});
}
for (const { pkg, chain, outs: o } of [...nested.values()].sort((a, b) =>
  (a.pkg + a.chain.join(">")).localeCompare(b.pkg + b.chain.join(">")))) {
  const name = chain.at(-1);
  const parent = pkgs.get(pkg);
  if (manual.nested.has(name)) continue;
  const lock = locks.get(parent.name);
  const manualVersions = manual.nestedVersions.get(name);
  // Without a lockfile the version is not known; a manual entry names one.
  if (!lock && manualVersions) continue;
  // Node resolution: the nested copy first, then the hoisted ones above it
  // (the sourcemap shows the layout of the build that made the bundle,
  // which can differ from the lockfile's).
  let entry;
  for (let k = chain.length - 1; lock && !entry && k >= 0; k--) {
    entry = lock["node_modules/" + [...chain.slice(0, k), name].join("/node_modules/")];
  }
  if (!entry) {
    fail(`${name} (${chain.join(" > ")}) is bundled inside ${parent.name}: ` +
      (lock ? "not in its !lock file" : `add a !lock for ${parent.name}, or entries (or a !nested line) for ${name}`));
    continue;
  }
  if (emitted.has(name + "@" + entry.version) || manualVersions?.has(entry.version)) continue;
  if (manualVersions) {
    fail(`${name} is ${entry.version} in the lockfile of ${parent.name}, ${manualPath} has it at ${[...manualVersions].join(", ")}`);
    continue;
  }
  emitted.add(name + "@" + entry.version);
  const lic = manual.licence.get(name) ?? entry.license ?? "unknown";
  lines.push(`${slug(name, entry.version)} ${tarball(name, entry.version)}!* ` +
    `${name} ${entry.version} (bundled in ${parent.name} ${parent.version})|${lic}|Duck-UI ${[...o].sort().join(", ")}`);
}

if (errors.length) {
  for (const e of errors) console.error(e);
  process.exit(1);
}
for (const l of [...lines, ...manual.entries]) console.log(l);
// The !drop lines, for the expansion step.
for (const d of manual.drop) console.log("!drop " + d);
