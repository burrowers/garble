#!/bin/bash
# Keep successful logs short and publish the slowest tests on each runner.
set -euo pipefail

log=$(mktemp)
trap 'rm -f "$log"' EXIT
status=0
go test -v "$@" ./... >"$log" 2>&1 || status=$?
if (( status )); then
	cat "$log"
else
	awk '/^(ok|\?)[[:space:]]/ {print}' "$log"
fi

{
	echo '### Slowest Go tests (including subtests)'
	echo '~~~'
	awk '$1 == "---" && ($2 == "PASS:" || $2 == "FAIL:") {
		gsub(/[()]/, "", $4)
		print $4, $3
	}' "$log" | sort -rn | sed -n '1,20p'
	echo '~~~'
} | tee -a "$GITHUB_STEP_SUMMARY"
exit "$status"
