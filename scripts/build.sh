#!/bin/bash
# Build bin/sup stamped with its version, YYMMDD.N (the build date, N = the
# repository's git revision count, `git rev-list --count HEAD`), and swap it
# in atomically: overwriting a running binary in place gets later execs
# killed on macOS.
set -euo pipefail
cd "$(dirname "$0")/.."
v="$(date +%y%m%d).$(git rev-list --count HEAD)"
go build -ldflags "-X github.com/shaun/supervisor/internal/upgrade.Stamp=$v" -o bin/sup.new ./cmd/sup
mv -f bin/sup.new bin/sup
echo "built sup $v"
