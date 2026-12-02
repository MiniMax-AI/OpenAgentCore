#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
OAC_PROXY_ENV="${OAC_PROXY_ENV:-$HOME/.config/openagentcore/proxy.env}"
OAC_MODEL_ENV="${OAC_MODEL_ENV:-$HOME/oac-w0/model.env}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"
ACCEPT_DB="${OAC_G4_ACCEPT_DB:-oac_g4_accept}"
ANTHROPIC_NODE_MODULES="${ANTHROPIC_NODE_MODULES:-}"

if [ -z "$ANTHROPIC_NODE_MODULES" ] && [ -d "$HOME/oac-w0/ma/node_modules/@anthropic-ai/sdk" ]; then
  ANTHROPIC_NODE_MODULES="$HOME/oac-w0/ma/node_modules"
fi
if [ -z "$ANTHROPIC_NODE_MODULES" ]; then
  echo "ANTHROPIC_NODE_MODULES must point to node_modules containing @anthropic-ai/sdk" >&2
  exit 1
fi

HOST_NODE24="${OAC_NODE_BIN:-}"
if [ -z "$HOST_NODE24" ] && command -v fnm >/dev/null 2>&1; then
  HOST_NODE24=$(fnm exec --using=24 which node 2>/dev/null || true)
fi
if [ -z "$HOST_NODE24" ]; then
  HOST_NODE24=$(command -v node || true)
fi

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
  if [ -z "$HOST_NODE24" ] || [ ! -x "$HOST_NODE24" ]; then
    echo "Node binary required to build harnesses/minimax-code/dist/worker.bundle.mjs" >&2
    exit 1
  fi
  (cd harnesses/minimax-code && "$HOST_NODE24" build.mjs)
fi

cleanup() {
  rm -rf vendor bin/oac-server-g4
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

ENV_ARGS=()
if [ -f "$OAC_PROXY_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_PROXY_ENV")")
fi
RUN_REAL=0
if [ "${OAC_G4_SKIP_REAL:-0}" != "1" ] && [ -f "$OAC_MODEL_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_MODEL_ENV")")
  RUN_REAL=1
fi

MYSQL_PW_VAL=$(tr -d "\r\n" < "$(readlink -f "$MYSQL_PW_FILE")")
docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -uroot -e "DROP DATABASE IF EXISTS \`$ACCEPT_DB\`; CREATE DATABASE \`$ACCEPT_DB\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;" 2>/dev/null
NM_HOST_DIR=$(readlink -f "$ANTHROPIC_NODE_MODULES")
NODE24_MOUNT=()
CONTAINER_NODE_BIN="/usr/local/bin/node"
if [ -n "$HOST_NODE24" ] && [ -x "$HOST_NODE24" ]; then
  NODE24_PREFIX=$(dirname "$(dirname "$(readlink -f "$HOST_NODE24")")")
  NODE24_MOUNT=(-v "$NODE24_PREFIX:/opt/node24:ro")
  CONTAINER_NODE_BIN="/opt/node24/bin/node"
fi

docker run --rm \
  --device /dev/kvm \
  --network host \
  --security-opt seccomp=unconfined \
  --security-opt apparmor=unconfined \
  --security-opt systempaths=unconfined \
  "${ENV_ARGS[@]}" \
  -v /etc/ssl/certs:/etc/ssl/certs:ro \
  -v "$PWD:/work" \
  -v "$NM_HOST_DIR:/sdk_nm:ro" \
  "${NODE24_MOUNT[@]}" \
  -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
  -e "MSB_HOME=/work/.msb-home" \
  -e "HOME=/work/.msb-home" \
  -e "LD_LIBRARY_PATH=/work/.msb-home/lib" \
  -e "NODE_USE_ENV_PROXY=1" \
  -e "OAC_MYSQL_PW=$MYSQL_PW_VAL" \
  -e "OAC_G4_ACCEPT_DB=$ACCEPT_DB" \
  -e "RUN_REAL=$RUN_REAL" \
  -e "ANTHROPIC_SDK_PATH=/sdk_nm/@anthropic-ai/sdk/index.mjs" \
  -e "CONTAINER_NODE_BIN=$CONTAINER_NODE_BIN" \
  -w /work \
  node:22-bookworm-slim \
  bash -c '
    set -euo pipefail
    for host in 127.0.0.1 localhost HOST_GATEWAY; do
      case ",${NO_PROXY:-}," in *",$host,"*) ;; *) export NO_PROXY="${NO_PROXY:+${NO_PROXY},}$host" ;; esac
      case ",${no_proxy:-}," in *",$host,"*) ;; *) export no_proxy="${no_proxy:+${no_proxy},}$host" ;; esac
    done

    cleanup_inner() {
      for p in "${SRV_PID:-}" "${LLM_PID:-}"; do
        if [ -n "$p" ]; then
          kill "$p" 2>/dev/null || true
          wait "$p" 2>/dev/null || true
        fi
      done
      rm -rf /work/.msb-home/sandboxes/* /work/.msb-home/volumes/* /work/.msb-home/run/* 2>/dev/null || true
    }
    trap cleanup_inner EXIT

    wait_ready() {
      local pid="$1" name="$2" logf="$3" max="$4" interval="$5" url="$6"
      for _ in $(seq 1 "$max"); do
        if ! kill -0 "$pid" 2>/dev/null; then
          echo "$name exited before ready:" >&2
          tail -n 60 "$logf" >&2 || true
          return 1
        fi
        if "$CONTAINER_NODE_BIN" -e "fetch(process.argv[1]).then(r=>process.exit(r.ok?0:1)).catch(()=>process.exit(1))" "$url"; then
          return 0
        fi
        sleep "$interval"
      done
      echo "$name readiness timeout ($url):" >&2
      tail -n 60 "$logf" >&2 || true
      return 1
    }

    PORT=18089 "$CONTAINER_NODE_BIN" /work/scripts/g4/scripted-llm.mjs > /tmp/g4-llm.log 2>&1 &
    LLM_PID=$!
    for _ in $(seq 1 50); do
      if ! kill -0 "$LLM_PID" 2>/dev/null; then
        echo "scripted-llm exited early:" >&2
        tail -n 40 /tmp/g4-llm.log >&2 || true
        exit 1
      fi
      if "$CONTAINER_NODE_BIN" -e "fetch(process.argv[1]).then(()=>process.exit(0)).catch(()=>process.exit(1))" http://127.0.0.1:18089/; then
        break
      fi
      sleep 0.1
      if [ "$_" = "50" ]; then
        echo "scripted-llm readiness timeout" >&2
        exit 1
      fi
    done

    /work/bin/oac-server-g4 \
      -addr 127.0.0.1:18080 \
      -rpc-addr 127.0.0.1:18081 \
      -worker-addr :18082 \
      -worker-public-url http://HOST_GATEWAY:18082/rpc \
      -dsn "root:${OAC_MYSQL_PW}@tcp(127.0.0.1:33306)/${OAC_G4_ACCEPT_DB}" \
      -harness-dir /work/harnesses/minimax-code \
      -node-bin "$CONTAINER_NODE_BIN" \
      -sandbox-provider microsandbox \
      -msb-home /work/.msb-home \
      -msb-image node:22-bookworm-slim > /tmp/g4-oac-server.log 2>&1 &
    SRV_PID=$!
    wait_ready "$SRV_PID" "oac-server-g4" /tmp/g4-oac-server.log 150 0.1 http://127.0.0.1:18080/healthz

    echo "=== G4 Official Anthropic SDK Acceptance (scripted + MicroSandbox) ==="
    if ! OAC_BASE_URL=http://127.0.0.1:18080 SCRIPTED_LLM_URL=http://127.0.0.1:18089 MODE=scripted \
      "$CONTAINER_NODE_BIN" /work/scripts/g4/sdk-acceptance.mjs; then
      echo "--- g4-oac-server.log ---" >&2
      tail -n 60 /tmp/g4-oac-server.log >&2 || true
      exit 1
    fi

    if [ "$RUN_REAL" = "1" ]; then
      echo "=== G4 Official Anthropic SDK Acceptance (real model + MicroSandbox) ==="
      if ! OAC_BASE_URL=http://127.0.0.1:18080 MODE=real \
        "$CONTAINER_NODE_BIN" /work/scripts/g4/sdk-acceptance.mjs; then
        echo "--- g4-oac-server.log ---" >&2
        tail -n 60 /tmp/g4-oac-server.log >&2 || true
        exit 1
      fi
    fi
  '
