#!/bin/bash
# Build bin/sup stamped with its version, YYMMDD.N (N = that day's build
# count, kept in .build-rev), and swap it in atomically: overwriting a running
# binary in place gets later execs killed on macOS.
set -euo pipefail
cd "$(dirname "$0")/.."
day=$(date +%y%m%d)
n=1
if [[ -f .build-rev ]]; then
	read -r d c < .build-rev || true
	if [[ "${d:-}" == "$day" ]]; then n=$((c + 1)); fi
fi
v="$day.$n"
go build -ldflags "-X github.com/shaun/supervisor/internal/upgrade.Stamp=$v" -o bin/sup.new ./cmd/sup
mv -f bin/sup.new bin/sup
echo "$day $n" > .build-rev
echo "built sup $v"
