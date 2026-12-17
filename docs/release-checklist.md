# Release checklist: clean VMs

The repository has no CI, so this checklist is the only check of the
zips. Before publishing a release, run it by hand once per OS on a clean
VM: a fresh install with no DuckDB, Go, Node or developer tools, and a
user that never ran metis. Cut the network for the whole VM, not only for
the programs in the zip, so a program metis starts from elsewhere cannot
get out either.

## Per OS

| OS | VM | Network off |
|---|---|---|
| Linux | Ubuntu LTS, desktop or server, amd64 (arm64 if at hand) | disconnect the VM's network adapter |
| macOS | current macOS on Apple silicon | turn Wi-Fi off, unplug Ethernet |
| Windows | Windows 11 amd64, Defender and SmartScreen on (the default) | disconnect the VM's network adapter |

## Steps

1. With the network on, download the platform's zip and `SHA256SUMS` from
   the draft release in a browser (so macOS and Windows mark the files as
   downloaded, like for a user). Copy `examples/shop` from the repo too.
2. Check the checksum and unzip as the README says. On macOS and Windows,
   follow "macOS and Windows block the download" in the README and note
   anything it does not cover.
3. Turn the network off. Check it is off: a browser cannot open
   `https://extensions.duckdb.org/`.
4. `metis doctor -w <shop>`: every line ok, all six extensions found.
5. `cd <shop>` and `metis run`: exit 0, and
   `data/mart/sales_by_segment_month.parquet` exists.
6. `metis serve` in `<shop>`: the browser opens the UI on `127.0.0.1`.
   Run `SELECT count(*) FROM shop.orders` in it and see the result.
7. Stop serve with CTRL+C: it exits, and no `duckdb` process is left
   (Activity Monitor, Task Manager, `ps`).
8. Check that nothing was written outside the unzipped folder and the
   workspace, for example no `~/.duckdb` folder.

Note the VM image, the release version and any deviation in the release
notes or an issue.

## Third-party notices

`LICENSES/THIRD_PARTY_NOTICES.md` lists the third-party code linked into
`metis`, `bin/duckdb` and the extensions. If the DuckDB pin, an extension,
a vcpkg dependency of an extension or a Go module changed since the last
release, review the list in `scripts/lib/notices.sh` and the versions in
`versions.env` (the comments there say where each comes from), then run
`scripts/update-checksums.sh <version>`. It fails when an extension build
or a linked library version no longer matches `versions.env`, but it
cannot notice a newly added library. Check that the notices file is in the
zip and flag any licence that is not permissive.

Some licence texts sit inside DuckDB's own sources, not in `third_party/`
(for example `src/include/duckdb/execution/merge_sort_tree.hpp`). On a
DuckDB pin change, search `src/` of the new tag for `Copyright` and
`Permission is hereby granted` outside the DuckDB header, for the CLI and
for the DuckDB commit duckdb-wasm uses. A URL ending in
`#L<first>-L<last>` takes only those lines of a file; the build fails when
they are not all comment lines, so a moved block shows up as an error.

The Duck-UI part of that file lists the third-party code inside the Duck-UI
bundle. If `DUCKUI_VERSION` changed, review `notices/duck-ui/manual.list`
(the refs and versions of the prebuilt bundles and the wasm, the comments
say where each comes from) and run `scripts/update-duckui-notices.sh`. It
rebuilds Duck-UI from the tag, fails unless that build is the release
tarball, and fails when a package, a dist file or a checked version is not
accounted for in `manual.list`. It cannot see code a wasm links without a
trace (the Rust crates in the WebLLM tokenizer, see the notes in the notices
file). Review the diff of `notices/duck-ui/<version>.list` and
`checksums/duck-ui-<version>.sha256`.

`mysql_scanner` links MariaDB Connector/C (LGPL-2.1-or-later) statically,
and upstream publishes that binary under LGPL-2.1, so its corresponding
source ships with it (`scripts/lib/sources.sh`). The `release` job fails
when a zip ships `mysql_scanner` without it or the asset is missing. On the
draft release, check by hand:

- Every zip has `LICENSES/sources/` with `README.md`, the
  `mariadb-connector-c-<version>.tar.gz` of the version in `versions.env`
  and `vcpkg_ports/libmariadb/` with the `.diff` patches.
- The release has the asset `metis-<version>-mysql_scanner-sources.tar.gz`
  (the connector, duckdb-mysql, database-connector, extension-ci-tools and
  DuckDB source tarballs, a README and `SHA256SUMS`). It is in the
  release's `SHA256SUMS`, and its own `SHA256SUMS` checks
  (`sha256sum -c SHA256SUMS` after unpacking).
- The `THIRD_PARTY_NOTICES.md` and `LICENSES/sources/README.md` in the zip
  name that asset.
- If the DuckDB pin, `MYSQL_SCANNER_REF` or `MARIADB_CONNECTOR_C_VERSION`
  changed, the header of `scripts/lib/sources.sh` (where the inputs come
  from) still holds for the new DuckDB tag. Update `DATABASE_CONNECTOR_REF`,
  `EXTENSION_CI_TOOLS_REF`, `VCPKG_BASELINE` and
  `VCPKG_DUCKDB_PORTS_BASELINE` in `versions.env`, then run
  `scripts/update-checksums.sh`: it checks them and pins the new tarballs.

Blockers. Do not publish a release while any of these is open (label
`release-blocker`):

- None open.
