#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
OAC_PROXY_ENV="${OAC_PROXY_ENV:-$HOME/.config/openagentcore/proxy.env}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"

FFI_CACHE="$OAC_CACHE_DIR/c04e6256ee24335e2de4635361d5ae53674573818859113474020274d1fd0a29.so"
MSB_ARCHIVE="$OAC_CACHE_DIR/microsandbox-oac-v0.7.11-2-linux-x86_64.tar.gz"
EXPECTED_SHA="c04e6256ee24335e2de4635361d5ae53674573818859113474020274d1fd0a29"

actual_sha=$(sha256sum "$FFI_CACHE" | awk '{print $1}')
if [ "$actual_sha" != "$EXPECTED_SHA" ]; then
  echo "FFI sha256 mismatch: $actual_sha != $EXPECTED_SHA" >&2
  exit 1
fi

# Ensure minimax-code worker bundle is built.
if [ ! -f harnesses/minimax-code/dist/worker.bundle.mjs ]; then
  (cd harnesses/minimax-code && node build.mjs)
fi

cleanup() {
  rm -rf vendor bin/oac-g3-msb.test bin/fake-harness
}
trap cleanup EXIT

"$GO_BIN" mod vendor
FFI_TARGET=$(find vendor -path '*/internal/bundle/bundles/libmicrosandbox_go_ffi-linux-amd64.so' | head -n 1)
if [ -z "$FFI_TARGET" ]; then
  echo "missing FFI target inside vendor/" >&2
  exit 1
fi
cp "$FFI_CACHE" "$FFI_TARGET"
chmod 755 "$FFI_TARGET"

mkdir -p bin
CGO_ENABLED=1 "$GO_BIN" build -mod=vendor -o bin/fake-harness ./cmd/fake-harness
CGO_ENABLED=1 "$GO_BIN" test -mod=vendor -tags microsandbox -c -o bin/oac-g3-msb.test ./internal/integration

MSB_HOME_LOCAL="$PWD/.msb-home"
mkdir -p "$MSB_HOME_LOCAL/bin" "$MSB_HOME_LOCAL/lib" "$MSB_HOME_LOCAL/cache" "$MSB_HOME_LOCAL/db" "$MSB_HOME_LOCAL/run" "$MSB_HOME_LOCAL/sandboxes"
tar -xzf "$MSB_ARCHIVE" -C "$MSB_HOME_LOCAL/bin" msb
tar -xzf "$MSB_ARCHIVE" -C "$MSB_HOME_LOCAL/lib" libkrunfw.so.5.6.1
chmod 755 "$MSB_HOME_LOCAL/bin/msb" "$MSB_HOME_LOCAL/lib/libkrunfw.so.5.6.1"
ln -sf libkrunfw.so.5.6.1 "$MSB_HOME_LOCAL/lib/libkrunfw.so.5"
ln -sf libkrunfw.so.5 "$MSB_HOME_LOCAL/lib/libkrunfw.so"

OCI_HOST_DIR=$(readlink -f "$MSB_OCI_IMAGE_DIR")
if [ ! -f "$MSB_HOME_LOCAL/cache/.node22-loaded" ]; then
  docker run --rm \
    --security-opt seccomp=unconfined \
    --security-opt apparmor=unconfined \
    -v /etc/ssl/certs:/etc/ssl/certs:ro \
    -v "$OCI_HOST_DIR:/w0/images/node22-oci:ro" \
    -v "$PWD:/work" \
    -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
    -e "MSB_HOME=/work/.msb-home" \
    -e "HOME=/work/.msb-home" \
    -e "LD_LIBRARY_PATH=/work/.msb-home/lib" \
    -w /work \
    node:22-bookworm-slim \
    bash -c 'tar -cf - -C /w0/images/node22-oci . | /work/.msb-home/bin/msb load -t node:22-bookworm-slim'
  touch "$MSB_HOME_LOCAL/cache/.node22-loaded"
fi

ENV_ARGS=()
if [ -f "$OAC_PROXY_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_PROXY_ENV")")
fi

MYSQL_PW_HOST=$(readlink -f "$MYSQL_PW_FILE")
MYSQL_PW_VAL=$(tr -d "\r\n" < "$MYSQL_PW_HOST")

docker run --rm \
  --device /dev/kvm \
  --network host \
  --security-opt seccomp=unconfined \
  --security-opt apparmor=unconfined \
  --security-opt systempaths=unconfined \
  "${ENV_ARGS[@]}" \
  -v /etc/ssl/certs:/etc/ssl/certs:ro \
  -v "$PWD:/work" \
  -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
  -e "MSB_HOME=/work/.msb-home" \
  -e "HOME=/work/.msb-home" \
  -e "LD_LIBRARY_PATH=/work/.msb-home/lib" \
  -e "MSB_PROBE_IMAGE=node:22-bookworm-slim" \
  -e "OAC_MINIMAX_CODE_DIR=/work/harnesses/minimax-code" \
  -e "OAC_NODE_BIN=/usr/local/bin/node" \
  -e "OAC_TEST_MYSQL_DSN=root:${MYSQL_PW_VAL}@tcp(127.0.0.1:33306)/" \
  -e "OAC_FAKE_HARNESS_BIN=/work/bin/fake-harness" \
  -w /work/internal/integration \
  node:22-bookworm-slim \
  /work/bin/oac-g3-msb.test -test.v -test.run TestG3MicroSandboxLiveKVME2E
