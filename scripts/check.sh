#!/usr/bin/env bash
# Local check before a merge. `check` runs it, and `gm` runs it with CHECK_MERGE=1.
#   scripts/check.sh          checks that fit the change (see below)
#   scripts/check.sh --full   everything on all three systems, for a release
#   scripts/check.sh -h       this help
# Always, on this machine: go test ./..., golangci-lint, go vet for GOOS=windows and GOOS=linux.
# Besides that, from the files changed since the merge base with origin/main (committed, staged,
# unstaged and untracked):
#   Linux or Unix code changed: go test ./... in a Linux container (native arm64 golang image).
#   Windows code changed: the tests in the Parallels VM (scripts/test-windows.sh), but only with
#     CHECK_MERGE=1 or --full, because there is one VM and several branches in progress.
#     Without either, the rest runs and the script exits 3 when it all passed.
# go.mod and go.sum count as both. Embedded files and testdata do not count (only .go files do).
# Windows code is a *_windows.go or *_windows_test.go file (also with a _<goarch> part), or a file whose //go:build line
# names windows. Linux or Unix code is a *_linux or *_unix file, or a file whose //go:build
# line names linux or unix or excludes windows.
# Environment: METIS_HOME (real-engine tests; the dev build of the main worktree is used when it
# is unset), METIS_HOME_WINDOWS (see test-windows.sh), CHECK_MERGE=1.
# Exit codes: 0 all passed, 1 a part failed, 2 bad usage, 3 all passed but the VM tests were
# skipped (Windows code changed and neither CHECK_MERGE=1 nor --full was given).

set -euo pipefail

readonly exit_merge_tests_skipped=3
readonly linux_image="golang:1.25-bookworm"
readonly go_module_cache_volume="metis-check-gomod"

usage() {
	sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'
}

full=false
case "${1:-}" in
"") ;;
--full) full=true ;;
-h | --help)
	usage
	exit 0
	;;
*)
	usage >&2
	exit 2
	;;
esac
[ $# -le 1 ] || {
	usage >&2
	exit 2
}

repo_root=$(git rev-parse --show-toplevel)
cd "$repo_root"
# golangci-lint is installed with `go install`, which may not be on PATH in a non-login shell.
PATH="$PATH:$HOME/go/bin"

merge_base=""
for base_ref in origin/main main; do
	if merge_base=$(git merge-base "$base_ref" HEAD 2>/dev/null); then
		break
	fi
done
[ -n "$merge_base" ] || {
	echo "check: no origin/main or main to compare with" >&2
	exit 1
}

# changed_files lists the files that differ from the merge base, deleted ones included.
changed_files() {
	{
		git diff --name-only "$merge_base" --
		git ls-files --others --exclude-standard
	} | sort -u
}

# build_constraint prints the //go:build expression of a file, as it is now or, for a deleted
# file, as it was at the merge base.
build_constraint() {
	local file=$1
	if [ -e "$file" ]; then
		grep -m1 '^//go:build ' "$file" || true
	else
		git show "$merge_base:$file" 2>/dev/null | grep -m1 '^//go:build ' || true
	fi
}

# is_windows_code succeeds for a Go file that is built only for, or also for, Windows by name or constraint.
is_windows_code() {
	local file=$1
	[[ $file =~ _windows(_(386|amd64|arm|arm64|loong64|mips|mips64|mips64le|mipsle|ppc64|ppc64le|riscv64|s390x|wasm))?(_test)?\.go$ ]] && return 0
	build_constraint "$file" | grep -Eq '(^|[^![:alnum:]_])windows([^[:alnum:]_]|$)'
}

# is_unix_code succeeds for a Go file that is built for Linux or Unix by name or constraint.
is_unix_code() {
	local file=$1
	[[ $file =~ _(linux|unix)(_(386|amd64|arm|arm64|loong64|mips|mips64|mips64le|mipsle|ppc64|ppc64le|riscv64|s390x|wasm))?(_test)?\.go$ ]] && return 0
	build_constraint "$file" | grep -Eq '(^|[^![:alnum:]_])(linux|unix)([^[:alnum:]_]|$)|!windows'
}

# resolve_metis_home sets METIS_HOME from the main worktree's dev build when it is unset, and
# says so when the real-engine tests will be skipped.
resolve_metis_home() {
	if [ -z "${METIS_HOME:-}" ]; then
		local platform main_worktree dev_home
		case "$(uname -s)-$(uname -m)" in
		Darwin-arm64) platform=osx_arm64 ;;
		Linux-x86_64) platform=linux_amd64 ;;
		Linux-aarch64 | Linux-arm64) platform=linux_arm64 ;;
		*) platform=unknown ;;
		esac
		# A fresh worktree has no dist/, so look in the main worktree.
		main_worktree=$(git worktree list --porcelain | awk '/^worktree /{print substr($0, 10); exit}')
		dev_home="$main_worktree/dist/metis-dev-$platform"
		if [ -x "$dev_home/bin/duckdb" ]; then
			export METIS_HOME="$dev_home"
		fi
	fi
	if [ -z "${METIS_HOME:-}" ]; then
		echo "check: METIS_HOME is not set and no dist/metis-dev-<platform> was found: the real-engine tests are SKIPPED"
	else
		echo "check: real-engine tests use METIS_HOME=$METIS_HOME"
	fi
}

failed_steps=()

# run_step runs a command, reports it, and remembers a failure so that the other steps still run.
run_step() {
	local name=$1
	shift
	echo "==> $name"
	if "$@"; then
		echo "--- ok: $name"
	else
		echo "--- FAILED: $name" >&2
		failed_steps+=("$name")
	fi
}

vet_for_os() {
	GOOS=$1 go vet ./...
}

# test_in_linux_container runs the tests in the native arm64 image. The amd64 image would run under
# Rosetta, which makes 6 internal/server tests fail only because it creates ~/.cache/rosetta.
# The source is mounted read-only. The real-engine tests skip here: METIS_HOME is a macOS build.
test_in_linux_container() {
	docker run --rm \
		--mount "type=bind,source=$repo_root,target=/src,readonly" \
		--mount "type=volume,source=$go_module_cache_volume,target=/go/pkg/mod" \
		--workdir /src \
		--env GOTOOLCHAIN=local --env GOCACHE=/tmp/go-build --env GOFLAGS=-mod=mod \
		"$linux_image" go test ./...
}

changed_file_list=$(changed_files)
windows_changed=false
unix_changed=false
while IFS= read -r file; do
	[ -n "$file" ] || continue
	# A dependency change reaches every system, so it counts as both.
	if [ "$file" = go.mod ] || [ "$file" = go.sum ]; then
		windows_changed=true
		unix_changed=true
		continue
	fi
	[[ $file == *.go ]] || continue
	if is_windows_code "$file"; then windows_changed=true; fi
	if is_unix_code "$file"; then unix_changed=true; fi
done <<<"$changed_file_list"

resolve_metis_home
run_step "go test ./..." go test ./...
run_step "golangci-lint" golangci-lint run ./...
run_step "go vet (windows)" vet_for_os windows
run_step "go vet (linux)" vet_for_os linux

if $full || $unix_changed; then
	run_step "go test ./... in a Linux container (real-engine tests skipped)" test_in_linux_container
fi

merge_tests_skipped=false
if $full || $windows_changed; then
	if $full || [ "${CHECK_MERGE:-}" = 1 ]; then
		run_step "tests in the Windows VM" scripts/test-windows.sh
	else
		merge_tests_skipped=true
		echo "check: Windows code changed; the VM tests run only with CHECK_MERGE=1 or --full"
	fi
fi

if [ "${#failed_steps[@]}" -gt 0 ]; then
	echo "check: FAILED: ${failed_steps[*]}" >&2
	exit 1
fi
if $merge_tests_skipped; then
	echo "check: passed, but the Windows VM tests were skipped (exit $exit_merge_tests_skipped)"
	exit "$exit_merge_tests_skipped"
fi
echo "check: passed"
