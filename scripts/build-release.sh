#!/usr/bin/env bash
# Builds what a release publishes next to the core image: the oac command for each
# platform with its checksum, and install.sh. Usage: scripts/build-release.sh v1.2.3 [out-dir]
set -euo pipefail
version="${1:?usage: scripts/build-release.sh <tag> [out-dir]}"
out="${2:-dist/release}"
cd "$(dirname "$0")/.."
mkdir -p "$out"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  name="oac-${target%/*}-${target#*/}"
  CGO_ENABLED=0 GOOS="${target%/*}" GOARCH="${target#*/}" \
    go build -trimpath -ldflags "-s -w -X main.version=$version" -o "$out/$name" ./cmd/oac
  (cd "$out" && { sha256sum "$name" 2>/dev/null || shasum -a 256 "$name"; } > "$name.sha256")
done
# The published install.sh installs the release it ships with, not whatever is latest.
sed "s/^version=latest previous=\$/version=$version previous=/" deploy/install.sh > "$out/install.sh"
grep -q "^version=$version previous=\$" "$out/install.sh"
chmod +x "$out/install.sh"
(cd "$out" && { sha256sum install.sh 2>/dev/null || shasum -a 256 install.sh; } > install.sh.sha256)
ls -l "$out"
echo "Core image for this release: ghcr.io/minimax-ai/openagentcore/core:$version (docker buildx build --platform linux/amd64,linux/arm64 -t <that> .)"
