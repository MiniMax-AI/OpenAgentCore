#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$PWD"

GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
OAC_PROXY_ENV="${OAC_PROXY_ENV:-$HOME/.config/openagentcore/proxy.env}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"
ACCEPT_DB="${OAC_G5_ACCEPT_DB:-oac_g5_accept}"
BROWSER_IMAGE="${OAC_G5_BROWSER_IMAGE:-oac-g5-browser:local}"

ANTHROPIC_NODE_MODULES="${ANTHROPIC_NODE_MODULES:-}"
if [ -z "$ANTHROPIC_NODE_MODULES" ] && [ -d "$HOME/oac-w0/ma/node_modules/@anthropic-ai/sdk" ]; then
  ANTHROPIC_NODE_MODULES="$HOME/oac-w0/ma/node_modules"
fi
if [ -z "$ANTHROPIC_NODE_MODULES" ]; then
  echo "ANTHROPIC_NODE_MODULES must point to node_modules containing @anthropic-ai/sdk" >&2
  exit 1
fi

PLAYWRIGHT_DIR="${PLAYWRIGHT_DIR:-/tmp/pw-node/node_modules/playwright}"
CHROMIUM_EXE="${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH:-$HOME/.cache/ms-playwright/chromium_headless_shell-1243/chrome-headless-shell-linux64/chrome-headless-shell}"
if [ ! -d "$PLAYWRIGHT_DIR" ] || [ ! -x "$CHROMIUM_EXE" ]; then
  echo "Playwright ($PLAYWRIGHT_DIR) or Chromium ($CHROMIUM_EXE) missing" >&2
  exit 1
fi

HOST_NODE24="${OAC_NODE_BIN:-}"
if [ -z "$HOST_NODE24" ] && command -v fnm >/dev/null 2>&1; then
  HOST_NODE24="$(fnm exec --using=24 which node 2>/dev/null || true)"
fi
if [ -z "$HOST_NODE24" ]; then
  HOST_NODE24="$(command -v node || true)"
fi
NODE24_PREFIX="$(dirname "$(dirname "$(readlink -f "$HOST_NODE24")")")"

if [ -f "$OAC_PROXY_ENV" ]; then
  set -a
  # shellcheck disable=SC1090
  . "$OAC_PROXY_ENV"
  set +a
fi

# Build cached browser runtime image once (node:22-bookworm-slim + Chromium shared libs).
if ! docker image inspect "$BROWSER_IMAGE" >/dev/null 2>&1; then
  echo "Building cached $BROWSER_IMAGE for headless Chromium E2E..."
  BUILD_DIR="/tmp/oac-g5-browser-img-$$"
  mkdir -p "$BUILD_DIR"
  cat > "$BUILD_DIR/Dockerfile" <<'DOCKEREOF'
FROM node:22-bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
  libatk1.0-0 libatk-bridge2.0-0 libcups2 libdrm2 libxkbcommon0 \
  libxcomposite1 libxdamage1 libxfixes3 libxrandr2 libgbm1 \
  libasound2 libpango-1.0-0 libcairo2 libnspr4 libnss3 \
  ca-certificates fonts-liberation && \
  rm -rf /var/lib/apt/lists/*
DOCKEREOF
  DOCKER_BUILD_ARGS=()
  for var in http_proxy https_proxy HTTP_PROXY HTTPS_PROXY no_proxy NO_PROXY; do
    if [ -n "${!var:-}" ]; then
      DOCKER_BUILD_ARGS+=(--build-arg "${var}=${!var}")
    fi
  done
  docker build --network host "${DOCKER_BUILD_ARGS[@]}" -t "$BROWSER_IMAGE" "$BUILD_DIR"
  rm -rf "$BUILD_DIR"
fi

INSTALL_DIR="/tmp/oac-g5-clean-$$"
cleanup() {
  rm -rf "$INSTALL_DIR"
}
trap cleanup EXIT

MYSQL_PW_VAL="$(tr -d '\r\n' < "$(readlink -f "$MYSQL_PW_FILE")")"
docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -uroot -e \
  "DROP DATABASE IF EXISTS \`$ACCEPT_DB\`; CREATE DATABASE \`$ACCEPT_DB\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;" 2>/dev/null

echo "=== G5 Step 1: Clean Mode-A Installation into $INSTALL_DIR ==="
OAC_INSTALL_DIR="$INSTALL_DIR" \
OAC_SANDBOX_PROVIDER="microsandbox" \
OAC_ADDR="127.0.0.1:18090" \
OAC_RPC_ADDR="127.0.0.1:18091" \
OAC_WORKER_ADDR=":18092" \
OAC_WORKER_PUBLIC_URL="http://HOST_GATEWAY:18092/rpc" \
OAC_MYSQL_DSN="root:${MYSQL_PW_VAL}@tcp(127.0.0.1:33306)/${ACCEPT_DB}" \
OAC_MSB_IMAGE="node:22-bookworm-slim" \
OAC_CACHE_DIR="$OAC_CACHE_DIR" \
OAC_NODE_BIN="$HOST_NODE24" \
GO_BIN="$GO_BIN" \
bash scripts/install-mode-a.sh

OCI_HOST_DIR="$(readlink -f "$MSB_OCI_IMAGE_DIR")"
NM_HOST_DIR="$(readlink -f "$ANTHROPIC_NODE_MODULES")"
PW_ROOT_HOST="$(dirname "$(dirname "$PLAYWRIGHT_DIR")")"
CHR_CACHE_HOST="$(readlink -f "$HOME/.cache/ms-playwright")"
CHR_REL="${CHROMIUM_EXE#$HOME/.cache/ms-playwright/}"

ENV_ARGS=()
if [ -f "$OAC_PROXY_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_PROXY_ENV")")
fi

echo "=== G5 Step 2 & 3: Start Mode-A, Official SDK + Restart Recovery, Real Chromium Console E2E ==="
docker run --rm \
  --device /dev/kvm \
  --network host \
  --security-opt seccomp=unconfined \
  --security-opt apparmor=unconfined \
  --security-opt systempaths=unconfined \
  "${ENV_ARGS[@]}" \
  -v /etc/ssl/certs:/etc/ssl/certs:ro \
  -v "$REPO_ROOT:/work:ro" \
  -v "$INSTALL_DIR:$INSTALL_DIR" \
  -v "$NODE24_PREFIX:$NODE24_PREFIX:ro" \
  -v "$OCI_HOST_DIR:/w0/images/node22-oci:ro" \
  -v "$NM_HOST_DIR:/sdk_nm:ro" \
  -v "$PW_ROOT_HOST:/pw-node:ro" \
  -v "$CHR_CACHE_HOST:/ms-playwright:ro" \
  -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
  -e "INSTALL_DIR=$INSTALL_DIR" \
  -e "CONTAINER_NODE_BIN=$HOST_NODE24" \
  -e "ANTHROPIC_SDK_PATH=/sdk_nm/@anthropic-ai/sdk/index.mjs" \
  -e "PLAYWRIGHT_MODULE=/pw-node/node_modules/playwright" \
  -e "PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/ms-playwright/$CHR_REL" \
  -e "REPORT_FILE=/tmp/oac-g5-restart-report.json" \
  -w "$INSTALL_DIR" \
  "$BROWSER_IMAGE" \
  bash -c '
    set -euo pipefail
    for h in 127.0.0.1 localhost HOST_GATEWAY; do
      case ",${NO_PROXY:-}," in *",$h,"*) ;; *) export NO_PROXY="${NO_PROXY:+${NO_PROXY},}$h" ;; esac
      case ",${no_proxy:-}," in *",$h,"*) ;; *) export no_proxy="${no_proxy:+${no_proxy},}$h" ;; esac
    done

    cleanup_inner() {
      "$INSTALL_DIR/bin/oac-ctl" stop >/dev/null 2>&1 || true
      if [ -n "${LLM_PID:-}" ]; then
        kill "$LLM_PID" 2>/dev/null || true
        wait "$LLM_PID" 2>/dev/null || true
      fi
      rm -rf "$INSTALL_DIR/msb-home" "$INSTALL_DIR/data" 2>/dev/null || true
    }
    trap cleanup_inner EXIT

    tar -cf - -C /w0/images/node22-oci . | \
      MSB_HOME="$INSTALL_DIR/msb-home" LD_LIBRARY_PATH="$INSTALL_DIR/msb-home/lib" \
      "$INSTALL_DIR/msb-home/bin/msb" load -t node:22-bookworm-slim
    touch "$INSTALL_DIR/msb-home/cache/.image-loaded"

    PORT=18099 "$CONTAINER_NODE_BIN" /work/scripts/g4/scripted-llm.mjs > /tmp/g5-llm.log 2>&1 &
    LLM_PID=$!
    for _ in $(seq 1 50); do
      if "$CONTAINER_NODE_BIN" -e "fetch(process.argv[1]).then(()=>process.exit(0)).catch(()=>process.exit(1))" http://127.0.0.1:18099/; then
        break
      fi
      sleep 0.1
    done

    "$INSTALL_DIR/bin/oac-ctl" start
    "$INSTALL_DIR/bin/oac-ctl" status
    "$INSTALL_DIR/bin/oac-ctl" health

    echo "--- Running G5 Restart Recovery (SDK multi-turn + oac-ctl restart) ---"
    if ! OAC_BASE_URL=http://127.0.0.1:18090 \
      SCRIPTED_LLM_URL=http://127.0.0.1:18099 \
      OAC_CTL_BIN="$INSTALL_DIR/bin/oac-ctl" \
      OAC_PID_FILE="$INSTALL_DIR/data/oac-server.pid" \
      G5_RESTART_REPORT_JSON="$REPORT_FILE" \
      "$CONTAINER_NODE_BIN" /work/scripts/g5/restart-recovery.mjs; then
      echo "--- oac-server.log ---" >&2
      "$INSTALL_DIR/bin/oac-ctl" logs 120 >&2 || true
      exit 1
    fi
    cat "$REPORT_FILE" > "$INSTALL_DIR/restart-report.json"

    echo "--- Running G5 Real Browser Console E2E (Chromium Playwright) ---"
    if ! OAC_BASE_URL=http://127.0.0.1:18090 \
      SCRIPTED_LLM_URL=http://127.0.0.1:18099 \
      "$CONTAINER_NODE_BIN" /work/scripts/g5/console-e2e.mjs; then
      echo "--- oac-server.log ---" >&2
      "$INSTALL_DIR/bin/oac-ctl" logs 120 >&2 || true
      exit 1
    fi
  '

RESTART_SID="$(python3 -c "import json; print(json.load(open('$INSTALL_DIR/restart-report.json'))['session_id'])")"
REBUILD_CNT="$(docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -N -B -uroot "$ACCEPT_DB" -e \
  "SELECT COUNT(*) FROM events WHERE session_id = '$RESTART_SID' AND type = 'system.message' AND dedupe_key LIKE 'sandbox_rebuild:%';" 2>/dev/null)"
if [ "${REBUILD_CNT:-0}" -lt 1 ]; then
  echo "Expected L0 rebuild system.message event for $RESTART_SID, got count=$REBUILD_CNT" >&2
  exit 1
fi
echo "Verified L0 degraded rebuild system.message persisted for $RESTART_SID (count=$REBUILD_CNT)"
echo "=== G5 Acceptance Suite PASSED ==="
