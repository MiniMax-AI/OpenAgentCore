#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"
MMA_DIR="${OAC_MMA_BASELINE_DIR:-$HOME/oac-w0/ma}"
ANTHROPIC_NODE_MODULES="${ANTHROPIC_NODE_MODULES:-$MMA_DIR/node_modules}"
BENCH_DB_OAC="${OAC_G4_BENCH_DB_OAC:-oac_g4_bench_oac}"
BENCH_DB_MMA="${OAC_G4_BENCH_DB_MMA:-oac_g4_bench_mma}"

if [ ! -d "$MMA_DIR" ] || [ ! -f "$MMA_DIR/apps/tool-worker/dist/main.mjs" ]; then
  echo "OAC_MMA_BASELINE_DIR ($MMA_DIR) missing or lacks apps/tool-worker/dist/main.mjs" >&2
  exit 1
fi
if [ ! -d "$ANTHROPIC_NODE_MODULES/@anthropic-ai/sdk" ]; then
  echo "ANTHROPIC_NODE_MODULES ($ANTHROPIC_NODE_MODULES) missing @anthropic-ai/sdk" >&2
  exit 1
fi

HOST_NODE24="${OAC_NODE_BIN:-}"
if [ -z "$HOST_NODE24" ] && command -v fnm >/dev/null 2>&1; then
  HOST_NODE24=$(fnm exec --using=24 which node 2>/dev/null || true)
fi
if [ -z "$HOST_NODE24" ] || [ ! -x "$HOST_NODE24" ]; then
  echo "Node >=24 required for G4 benchmark (set OAC_NODE_BIN)" >&2
  exit 1
fi
NODE24_PREFIX=$(dirname "$(dirname "$(readlink -f "$HOST_NODE24")")")

FFI_CACHE="$OAC_CACHE_DIR/c04e6256ee24335e2de4635361d5ae53674573818859113474020274d1fd0a29.so"
MSB_ARCHIVE="$OAC_CACHE_DIR/microsandbox-oac-v0.7.11-2-linux-x86_64.tar.gz"
EXPECTED_SHA="c04e6256ee24335e2de4635361d5ae53674573818859113474020274d1fd0a29"

actual_sha=$(sha256sum "$FFI_CACHE" | awk '{print $1}')
if [ "$actual_sha" != "$EXPECTED_SHA" ]; then
  echo "FFI sha256 mismatch: $actual_sha != $EXPECTED_SHA" >&2
  exit 1
fi

if [ ! -f harnesses/minimax-code/dist/worker.bundle.mjs ] || \
   [ harnesses/minimax-code/worker.mjs -nt harnesses/minimax-code/dist/worker.bundle.mjs ]; then
  if [ -z "${ESBUILD_PATH:-}" ]; then
    ESBUILD_CAND=$(find "$ANTHROPIC_NODE_MODULES/.pnpm" -maxdepth 4 -path '*/node_modules/esbuild/lib/main.js' 2>/dev/null | head -n 1 || true)
    if [ -n "$ESBUILD_CAND" ]; then
      export ESBUILD_PATH="$(dirname "$(dirname "$ESBUILD_CAND")")"
    fi
  fi
  (cd harnesses/minimax-code && "$HOST_NODE24" build.mjs)
fi

cleanup() {
  rm -rf vendor bin/oac-server-g4 bin/msb-bridge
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
CGO_ENABLED=1 "$GO_BIN" build -mod=vendor -tags microsandbox -o bin/oac-server-g4 ./cmd/oac-server
CGO_ENABLED=1 "$GO_BIN" build -mod=vendor -tags microsandbox -o bin/msb-bridge ./scripts/g4/msb-bridge

MSB_HOME_LOCAL="$PWD/.msb-home"
mkdir -p "$MSB_HOME_LOCAL/bin" "$MSB_HOME_LOCAL/lib" "$MSB_HOME_LOCAL/cache" "$MSB_HOME_LOCAL/db" "$MSB_HOME_LOCAL/run" "$MSB_HOME_LOCAL/sandboxes" "$MSB_HOME_LOCAL/volumes"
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

MYSQL_PW_VAL=$(tr -d "\r\n" < "$(readlink -f "$MYSQL_PW_FILE")")
docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -uroot -e \
  "DROP DATABASE IF EXISTS \`$BENCH_DB_OAC\`; CREATE DATABASE \`$BENCH_DB_OAC\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin; DROP DATABASE IF EXISTS \`$BENCH_DB_MMA\`; CREATE DATABASE \`$BENCH_DB_MMA\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;" 2>/dev/null

MMA_HOST_DIR=$(readlink -f "$MMA_DIR")
NM_HOST_DIR=$(readlink -f "$ANTHROPIC_NODE_MODULES")

docker run --rm \
  --device /dev/kvm \
  --network host \
  --security-opt seccomp=unconfined \
  --security-opt apparmor=unconfined \
  --security-opt systempaths=unconfined \
  -v /etc/ssl/certs:/etc/ssl/certs:ro \
  -v "$PWD:/work" \
  -v "$MMA_HOST_DIR:/mma:ro" \
  -v "$NM_HOST_DIR:/sdk_nm:ro" \
  -v "$NODE24_PREFIX:/opt/node24:ro" \
  -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
  -e "MSB_HOME=/work/.msb-home" \
  -e "HOME=/work/.msb-home" \
  -e "LD_LIBRARY_PATH=/work/.msb-home/lib" \
  -e "OAC_MYSQL_PW=$MYSQL_PW_VAL" \
  -e "BENCH_DB_OAC=$BENCH_DB_OAC" \
  -e "BENCH_DB_MMA=$BENCH_DB_MMA" \
  -e "ANTHROPIC_SDK_PATH=/sdk_nm/@anthropic-ai/sdk/index.mjs" \
  -w /work \
  node:22-bookworm-slim \
  bash -c '
    set -euo pipefail
    NODE24=/opt/node24/bin/node
    PORT=18089 $NODE24 /work/scripts/g4/scripted-llm.mjs > /tmp/g4-bench-llm.log 2>&1 &
    LLM_PID=$!
    cleanup_inner() {
      for p in "${OAC_PID:-}" "${MMA_PID:-}" "${BRIDGE_PID:-}" "${LLM_PID:-}"; do
        if [ -n "$p" ]; then
          kill "$p" 2>/dev/null || true
          wait "$p" 2>/dev/null || true
        fi
      done
      rm -rf /work/.msb-home/sandboxes/* /work/.msb-home/volumes/* /work/.msb-home/run/* 2>/dev/null || true
    }
    trap cleanup_inner EXIT

    wait_ready() {
      local pid="$1" name="$2" logf="$3" max="$4" interval="$5" url="$6" hdr_k="${7:-}" hdr_v="${8:-}"
      for _ in $(seq 1 "$max"); do
        if ! kill -0 "$pid" 2>/dev/null; then
          echo "$name exited early:" >&2
          tail -n 60 "$logf" >&2 || true
          return 1
        fi
        if [ -n "$hdr_k" ]; then
          if $NODE24 -e "fetch(process.argv[1], {headers:{[process.argv[2]]:process.argv[3]}}).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" "$url" "$hdr_k" "$hdr_v"; then
            return 0
          fi
        else
          if $NODE24 -e "fetch(process.argv[1]).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" "$url"; then
            return 0
          fi
        fi
        sleep "$interval"
      done
      echo "$name readiness timeout ($url):" >&2
      tail -n 60 "$logf" >&2 || true
      return 1
    }

    for _ in $(seq 1 50); do
      if ! kill -0 "$LLM_PID" 2>/dev/null; then
        echo "scripted-llm exited early:" >&2
        tail -n 40 /tmp/g4-bench-llm.log >&2 || true
        exit 1
      fi
      if $NODE24 -e "fetch(process.argv[1]).then(()=>process.exit(0)).catch(()=>process.exit(1))" http://127.0.0.1:18089/; then break; fi
      sleep 0.1
      if [ "$_" = "50" ]; then echo "scripted-llm timeout" >&2; exit 1; fi
    done

    # 1. Benchmark OAC Go
    /work/bin/oac-server-g4 \
      -addr 127.0.0.1:18080 \
      -rpc-addr 127.0.0.1:18081 \
      -worker-addr :18082 \
      -worker-public-url http://HOST_GATEWAY:18082/rpc \
      -dsn "root:${OAC_MYSQL_PW}@tcp(127.0.0.1:33306)/${BENCH_DB_OAC}" \
      -harness-dir /work/harnesses/minimax-code \
      -node-bin "$NODE24" \
      -sandbox-provider microsandbox \
      -msb-home /work/.msb-home \
      -msb-image node:22-bookworm-slim > /tmp/g4-bench-oac.log 2>&1 &
    OAC_PID=$!
    wait_ready "$OAC_PID" "oac-server-g4" /tmp/g4-bench-oac.log 150 0.1 http://127.0.0.1:18080/healthz

    echo "=== Benchmarking OAC Go (MicroSandbox) ===" >&2
    if ! BENCH_TARGET=oac OAC_BASE_URL=http://127.0.0.1:18080 SCRIPTED_LLM_URL=http://127.0.0.1:18089 \
      $NODE24 /work/scripts/g4/bench.mjs > /tmp/bench_oac.json; then
      tail -n 60 /tmp/g4-bench-oac.log >&2 || true
      exit 1
    fi
    kill "$OAC_PID" 2>/dev/null || true
    wait "$OAC_PID" 2>/dev/null || true
    OAC_PID=""

    # 2. Benchmark MMA on identical MicroSandboxProvider bridge
    /work/bin/msb-bridge \
      -addr 127.0.0.1:18095 \
      -msb-home /work/.msb-home \
      -image node:22-bookworm-slim \
      -worker-path /mma/apps/tool-worker/dist/main.mjs \
      -worker-port 18400 > /tmp/g4-bench-bridge.log 2>&1 &
    BRIDGE_PID=$!
    wait_ready "$BRIDGE_PID" "msb-bridge" /tmp/g4-bench-bridge.log 50 0.1 http://127.0.0.1:18095/healthz

    MMA_MYSQL_PW_ENC=$($NODE24 -e "console.log(encodeURIComponent(process.env.OAC_MYSQL_PW || \"\"))")
    MMA_DIR=/mma \
    MMA_PORT=18400 \
    MSB_BRIDGE_URL=http://127.0.0.1:18095 \
    MMA_MYSQL_URL="mysql://root:${MMA_MYSQL_PW_ENC}@127.0.0.1:33306/${BENCH_DB_MMA}" \
    SCRIPTED_LLM_URL=http://127.0.0.1:18089 \
    MMA_API_KEY="sk-ma-g4-bench" \
    $NODE24 --experimental-strip-types /work/scripts/g4/mma-runner.mjs > /tmp/g4-bench-mma.log 2>&1 &
    MMA_PID=$!
    wait_ready "$MMA_PID" "mma-runner" /tmp/g4-bench-mma.log 150 0.2 http://127.0.0.1:18400/cma/v1/sessions x-api-key sk-ma-g4-bench

    echo "=== Benchmarking MMA (MicroSandbox) ===" >&2
    if ! BENCH_TARGET=mma MMA_BASE_URL=http://127.0.0.1:18400 MMA_API_KEY="sk-ma-g4-bench" SCRIPTED_LLM_URL=http://127.0.0.1:18089 \
      $NODE24 /work/scripts/g4/bench.mjs > /tmp/bench_mma.json; then
      echo "--- g4-bench-mma.log ---" >&2
      tail -n 60 /tmp/g4-bench-mma.log >&2 || true
      echo "--- g4-bench-bridge.log ---" >&2
      tail -n 60 /tmp/g4-bench-bridge.log >&2 || true
      exit 1
    fi
    kill "$MMA_PID" "$BRIDGE_PID" 2>/dev/null || true
    wait "$MMA_PID" "$BRIDGE_PID" 2>/dev/null || true
    MMA_PID=""
    BRIDGE_PID=""

    echo "=== G4 Benchmark Comparison & Gates ===" >&2
    BENCH_TARGET=compare OAC_BENCH_JSON=/tmp/bench_oac.json MMA_BENCH_JSON=/tmp/bench_mma.json \
      $NODE24 /work/scripts/g4/bench.mjs
  '
