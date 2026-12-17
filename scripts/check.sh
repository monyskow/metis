#!/usr/bin/env bash
# Local check before a merge. `check` runs it, and `gm` runs it with CHECK_MERGE=1.
#   scripts/check.sh          checks that fit the change (see below)
#   scripts/check.sh --full   everything on all three systems, for a release
#   scripts/check.sh -h       this help
# Always, on this machine: go test ./..., golangci-lint, go vet for GOOS=windows and GOOS=linux.
# Besides that, from the files changed since the merge base with origin/main (committed, staged,
# unstaged and untracked):
#   Linux or Unix code changed: go test ./... in a Linux container (native arm64 golang image).
#   Parallels VM tests (scripts/test-windows.sh), because there is one VM and several branches
#     in progress, only at merge: with CHECK_MERGE=1 when any .go file, go.mod or go.sum changed
#     (Windows bugs also hide in unmarked files, as in #126, #127 and #131), and with --full.
#     Without either, when any of those files changed the rest runs and the script exits 3 when
#     it all passed, so `check` does not record the commit and `gm` runs the VM tests; with no
#     such change there is no VM run.
# go.mod and go.sum count as Go changes and as Unix changes. Embedded files and testdata do not
# count (only .go files do). A .go file counts as Unix code when it has a system or architecture
# suffix or a //go:build line and `go list` shows it in the Linux build; a deleted file with such
# a mark counts too.
# Environment: METIS_HOME (real-engine tests; the dev build of the main worktree is used when it
# is unset), METIS_HOME_WINDOWS (see test-windows.sh), CHECK_MERGE=1.
# Exit codes: 0 all passed, 1 a part failed, 2 bad usage, 3 all passed but the VM tests were
# skipped (a .go file, go.mod or go.sum changed and neither CHECK_MERGE=1 nor --full was given).

set -euo pipefail

readonly exit_merge_tests_skipped=3
readonly linux_image="golang:1.25-bookworm"
readonly go_module_cache_volume="metis-check-gomod"

usage() {
	sed -n '2,/^$/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//'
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
		git diff --no-renames --name-only "$merge_base" --
		git ls-files --others --exclude-standard
	} | sort -u
}

# has_platform_marker succeeds for a file with a system or architecture suffix in its name
# (x_windows.go, x_linux_amd64_test.go) or with a //go:build line. Such a file can differ per system.
# The file is read as it is now and as it was at the merge base.
has_platform_marker() {
	local file=$1
	[[ $file =~ _(aix|android|darwin|dragonfly|freebsd|illumos|ios|js|linux|netbsd|openbsd|plan9|solaris|wasip1|windows|386|amd64|arm|arm64|loong64|mips|mips64|mips64le|mipsle|ppc64|ppc64le|riscv64|s390x|wasm)(_test)?\.go$ ]] && return 0
	# Both versions count: removing a constraint or a suffix changes where the file is built.
	if [ -e "$file" ] && grep -q '^//go:build ' "$file"; then
		return 0
	fi
	# Read into a variable: with pipefail, grep -q closing the pipe early could fail a pipeline.
	local base_content
	base_content=$(git show "$merge_base:$file" 2>/dev/null || true)
	grep -q '^//go:build ' <<<"$base_content"
}

# build_constraint_changed succeeds when the //go:build line of a file differs from the merge base,
# so a file that leaves the Linux build (linux -> windows) still counts for Linux.
build_constraint_changed() {
	local file=$1 base_content base_line current_line=""
	base_content=$(git show "$merge_base:$file" 2>/dev/null || true)
	base_line=$(grep -m1 '^//go:build ' <<<"$base_content" || true)
	[ ! -e "$file" ] || current_line=$(grep -m1 '^//go:build ' "$file" || true)
	[ "$base_line" != "$current_line" ]
}

# files_built_for_os prints the absolute paths of the Go files (tests included) that the Go
# tool builds for the given GOOS, so negated constraints such as !linux are handled too.
files_built_for_os() {
	GOOS=$1 go list -e -f '{{range .GoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .TestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}' ./...
}

# is_built_for_os <file> <list from files_built_for_os> succeeds for a changed file that has a
# platform marker and is part of that system's build. A file that no longer exists cannot be
# looked up, so a deleted or renamed-away file with a marker counts for every system.
is_built_for_os() {
	local file=$1 built_files=$2
	has_platform_marker "$file" || return 1
	[ -e "$file" ] || return 0
	grep -qxF "$repo_root/$file" <<<"$built_files"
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
go_changed=false
unix_changed=false
while IFS= read -r file; do
	[ -n "$file" ] || continue
	# A dependency change reaches every system, so it counts as both.
	if [ "$file" = go.mod ] || [ "$file" = go.sum ]; then
		go_changed=true
		unix_changed=true
		continue
	fi
	[[ $file == *.go ]] || continue
	go_changed=true
	if [ -z "${linux_files+x}" ]; then
		linux_files=$(files_built_for_os linux)
	fi
	if is_built_for_os "$file" "$linux_files" || build_constraint_changed "$file"; then
		unix_changed=true
	fi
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
if $full || { [ "${CHECK_MERGE:-}" = 1 ] && $go_changed; }; then
	run_step "tests in the Windows VM" scripts/test-windows.sh
elif $go_changed; then
	merge_tests_skipped=true
	echo "check: Go code changed; the VM tests run only with CHECK_MERGE=1 or --full"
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
