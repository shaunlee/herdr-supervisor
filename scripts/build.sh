#!/bin/bash
# Build bin/sup stamped with its version, YYMMDD.N (the build date, N = the
# repository's git revision count, `git rev-list --count HEAD`), and swap it
# in atomically: overwriting a running binary in place gets later execs
# killed on macOS.
#
# Also builds the Linux binaries (bin/sup-linux-amd64, bin/sup-linux-arm64)
# with the same version, for Linux machines and WSL on Windows.
set -euo pipefail
cd "$(dirname "$0")/.."
v="$(date +%y%m%d).$(git rev-list --count HEAD)"
ldflags="-X github.com/shaunlee/herdr-supervisor/internal/upgrade.Stamp=$v"
go build -ldflags "$ldflags" -o bin/sup.new ./cmd/sup
for arch in amd64 arm64; do
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -ldflags "$ldflags" -o "bin/sup-linux-$arch.new" ./cmd/sup
done
for arch in amd64 arm64; do
	mv -f "bin/sup-linux-$arch.new" "bin/sup-linux-$arch"
done
mv -f bin/sup.new bin/sup
echo "built sup $v (and bin/sup-linux-amd64, bin/sup-linux-arm64)"
