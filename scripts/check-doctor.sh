#!/usr/bin/env bash
# Check the output of `metis doctor` from a distribution: the UI is
# embedded, the platform is the expected one, all six bundled extensions
# load, and the Query.Farm trust file is there. Used by the build and smoke
# jobs in release.yml.
# Usage: scripts/check-doctor.sh FILE PLATFORM
set -euo pipefail

file="$1"
platform="$2"

for want in '^ui +Duck-UI v' '^platform +'"$platform"'$' \
  ' mssql +ok$' ' httpserver +ok$' ' sqlite_scanner +ok$' \
  ' postgres_scanner +ok$' ' mysql_scanner +ok$' ' excel +ok$' \
  ' query_farm +ok$'; do
  grep -Eq -- "$want" <(tr -d '\r' <"$file") ||
    { echo "::error::doctor output has no line matching '$want'"; exit 1; }
done
