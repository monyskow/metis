#!/usr/bin/env bash
# Run the Go tests in the local Parallels Windows VM.
#   scripts/test-windows.sh
# Test binaries are cross-compiled on this machine (one per package with tests), so the VM
# does not need Go. The VM reaches the repo through the shared Mac home folder (\\Mac\Home),
# so the repo must live under $HOME.
# Environment:
#   WINDOWS_VM            VM name (default "Windows 11")
#   WINDOWS_GOARCH        architecture of the test binaries (default amd64: metis ships no
#                         windows_arm64 build, and the ARM VM runs amd64 under emulation)
#   METIS_HOME_WINDOWS    folder of a Windows metis build (its bin\duckdb.exe) for the
#                         real-engine tests, as a path under $HOME; without it they skip.
#                         Those tests run `go build` in the VM, so Go must be installed there
#   WINDOWS_TEST_TIMEOUT  timeout of each test binary, like go test's -timeout (default 10m)
#   WINDOWS_GO_BIN        folder of go.exe in the VM, added to PATH when set; otherwise the VM's
#                         own PATH is used
# Exit codes: 0 all tests passed, 1 a test or a setup step failed.
# Every run uses its own folder under dist/, so it never touches files of other runs.

set -euo pipefail

readonly vm_name="${WINDOWS_VM:-Windows 11}"
readonly test_timeout="${WINDOWS_TEST_TIMEOUT:-10m}"
readonly goarch="${WINDOWS_GOARCH:-amd64}"

die() {
	echo "test-windows: $*" >&2
	exit 1
}

# to_windows_path turns a path relative to $HOME into its \\Mac\Home\... form.
to_windows_path() {
	# shellcheck disable=SC1003 # the quote holds a literal backslash for tr
	printf '\\\\Mac\\Home\\%s' "$(printf '%s' "$1" | tr '/' '\\')"
}

# ensure_vm_running starts or resumes the VM when it is not running.
ensure_vm_running() {
	local status
	status=$(prlctl status "$vm_name" | awk '{print $NF}')
	case "$status" in
	running) ;;
	suspended | paused) prlctl resume "$vm_name" ;;
	stopped) prlctl start "$vm_name" ;;
	*) die "unexpected VM status: $status" ;;
	esac
}

# wait_for_vm_session polls until the VM runs commands in the user session, because right
# after a start or resume the first exec fails while Windows boots.
wait_for_vm_session() {
	local waited=0 timeout_seconds=180
	until prlctl exec "$vm_name" --current-user cmd /c ver >/dev/null 2>&1; do
		[ "$waited" -lt "$timeout_seconds" ] || die "VM '$vm_name' did not accept commands within ${timeout_seconds}s"
		sleep 3
		waited=$((waited + 3))
	done
}

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
case "$repo_root" in
"$HOME"/*) repo_in_home=${repo_root#"$HOME"/} ;;
*) die "repo must live under \$HOME to be visible in the VM" ;;
esac

ensure_vm_running
wait_for_vm_session

mkdir -p dist
out_dir=$(mktemp -d "$repo_root/dist/wintest.XXXXXX")
trap 'rm -rf "$out_dir"' EXIT
out_in_home="$repo_in_home/dist/$(basename "$out_dir")"

# 'Stop' is for the setup only. A test binary that writes to stderr must not abort the run, so
# it is switched to 'Continue' around the binaries and pass or fail is decided by the exit code.
script="\$ErrorActionPreference='Stop'; \$failed=0"
if [ -n "${WINDOWS_GO_BIN:-}" ]; then
	script="$script; \$env:Path=\"$WINDOWS_GO_BIN;\$env:Path\""
fi
if [ -n "${METIS_HOME_WINDOWS:-}" ]; then
	home_in_home=${METIS_HOME_WINDOWS#"$HOME"/}
	[ "$home_in_home" != "$METIS_HOME_WINDOWS" ] || die "METIS_HOME_WINDOWS must be under \$HOME"
	metis_home_on_share=$(to_windows_path "$home_in_home")
	# The real-engine tests run `go build` in the VM, so fail early when it has no Go.
	script="$script; if (-not (Get-Command go -ErrorAction SilentlyContinue)) { Write-Error 'METIS_HOME_WINDOWS is set, but go is not on the PATH in the VM (set WINDOWS_GO_BIN or install Go there)'; exit 1 }"
fi

# Windows cannot use a \\server path as the working directory, and tests that change directory
# and back fail on a mapped share. So the sources are copied to a local folder of the VM, named
# after this run, and the test binaries (which stay on the share) run from there. The copy is
# removed at the end; nothing else in the VM is touched.
# Only files that git knows are copied (tracked, and untracked but not ignored): the ignored
# build/ and spike/ folders are huge. A tracked file deleted in the worktree is skipped.
source_stage="$out_dir/src"
mkdir -p "$source_stage"
git ls-files -z --cached --others --exclude-standard |
	while IFS= read -r -d '' tracked_file; do
		if [ -e "$tracked_file" ]; then
			printf '%s\0' "$tracked_file"
		fi
	done |
	rsync -a --from0 --files-from=- ./ "$source_stage/"
source_on_share=$(to_windows_path "$out_in_home/src")
work_dir="\$env:TEMP\\metis-check-$(basename "$out_dir")"
script="$script; \$work=\"$work_dir\""
script="$script; try { robocopy '$source_on_share' \$work /E /NFL /NDL /NJH /NJS /NP | Out-Null; if (\$global:LASTEXITCODE -ge 8) { throw 'copying the sources failed' }"

# The engine folder is copied too: DuckDB cannot list directories on the share.
if [ -n "${metis_home_on_share:-}" ]; then
	script="$script; robocopy '$metis_home_on_share' \"\$work.home\" /E /NFL /NDL /NJH /NJS /NP | Out-Null; if (\$global:LASTEXITCODE -ge 8) { throw 'copying METIS_HOME_WINDOWS failed' }; \$env:METIS_HOME=\"\$work.home\""
fi
packages=$(GOOS=windows GOARCH="$goarch" go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}|{{.ImportPath}}{{end}}' ./...)
while IFS= read -r line; do
	[ -n "$line" ] || continue
	package_dir=${line%%|*}
	import_path=${line#*|}
	test_exe="$out_dir/$(printf '%s' "$import_path" | tr '/.' '__').test.exe"
	CGO_ENABLED=0 GOOS=windows GOARCH="$goarch" go test -c -o "$test_exe" "$import_path"
	exe_in_home="$out_in_home/$(basename "$test_exe")"
	package_in_work=${package_dir#"$repo_root"}
	# Each binary runs from its package folder in the copy, like `go test` does.
	script="$script; Write-Host '=== $import_path'; Set-Location \"\$work${package_in_work//\//\\}\"; \$ErrorActionPreference='Continue'; \$global:LASTEXITCODE=\$null; if (Test-Path '$(to_windows_path "$exe_in_home")') { & '$(to_windows_path "$exe_in_home")' '-test.timeout=$test_timeout' } else { Write-Host 'test binary missing'; \$global:LASTEXITCODE=1 }; \$ErrorActionPreference='Stop'; if (\$global:LASTEXITCODE -ne 0) { \$failed=1 }"
done <<<"$packages"
script="$script } finally { Set-Location \$env:TEMP; Remove-Item -Recurse -Force \$work, \"\$work.home\" -ErrorAction SilentlyContinue }; exit \$failed"

# prlctl exec refuses a long command line with a misleading "Unable to open new session",
# so the commands go into a script file that the VM reads from the share.
printf '%s\n' "$script" >"$out_dir/run.ps1"
prlctl exec "$vm_name" --current-user powershell -NoProfile -ExecutionPolicy Bypass \
	-File "$(to_windows_path "$out_in_home/run.ps1")"
