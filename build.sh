#!/bin/sh
# Test, cross-compile binaries for all supported platforms, and pack the npm tarball into dist/.
set -e
cd "$(dirname "$0")"
go vet ./... && go test ./...
rm -rf npm/bin dist && mkdir -p npm/bin dist
for t in darwin/arm64/darwin-arm64 darwin/amd64/darwin-x64 linux/amd64/linux-x64 linux/arm64/linux-arm64 windows/amd64/win32-x64.exe; do
  os=${t%%/*}; rest=${t#*/}
  CGO_ENABLED=0 GOOS=$os GOARCH=${rest%%/*} go build -trimpath -ldflags="-s -w" -o "npm/bin/${rest#*/}" .
done
chmod +x npm/specgate.js
cp README.md npm/README.md
npm pack ./npm --pack-destination dist
