#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$PWD"

GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
OAC_PROXY_ENV="${OAC_PROXY_ENV:-$HOME/.config/openagentcore/proxy.env}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"
ACCEPT_DB="${OAC_G6_MA_ACCEPT_DB:-oac_g6_ma_accept}"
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
HOST_NODE24="$(readlink -f "$HOST_NODE24")"
NODE24_PREFIX="$(dirname "$(dirname "$HOST_NODE24")")"

if [ -f "$OAC_PROXY_ENV" ]; then
  set -a
  # shellcheck disable=SC1090
  . "$OAC_PROXY_ENV"
  set +a
fi

MYSQL_PW_VAL="$(tr -d '\r\n' < "$(readlink -f "$MYSQL_PW_FILE")")"
INSTALL_DIR="/tmp/oac-g6-ma-clean-$$"
cleanup() {
  if ! rm -rf "$INSTALL_DIR" 2>/dev/null; then
    docker run --rm -v "$INSTALL_DIR:$INSTALL_DIR" "$BROWSER_IMAGE" rm -rf "$INSTALL_DIR/msb-home" "$INSTALL_DIR/data" >/dev/null 2>&1 || true
    rm -rf "$INSTALL_DIR" 2>/dev/null || true
  fi
  docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -uroot -e \
    "DROP DATABASE IF EXISTS \`$ACCEPT_DB\`;" >/dev/null 2>&1 || true
}
trap cleanup EXIT

docker exec -e MYSQL_PWD="$MYSQL_PW_VAL" oac-w0-mysql mysql -uroot -e \
  "DROP DATABASE IF EXISTS \`$ACCEPT_DB\`; CREATE DATABASE \`$ACCEPT_DB\` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;" 2>/dev/null

echo "=== G6.4 Step 1: Clean Mode-A Installation into $INSTALL_DIR ==="
OAC_INSTALL_DIR="$INSTALL_DIR" \
OAC_SANDBOX_PROVIDER="microsandbox" \
OAC_ADDR="127.0.0.1:18094" \
OAC_RPC_ADDR="127.0.0.1:18095" \
OAC_WORKER_ADDR=":18096" \
OAC_WORKER_PUBLIC_URL="http://HOST_GATEWAY:18096/rpc" \
OAC_MYSQL_DSN="root:${MYSQL_PW_VAL}@tcp(127.0.0.1:33306)/${ACCEPT_DB}" \
OAC_MSB_IMAGE="node:22-bookworm-slim" \
OAC_CACHE_DIR="$OAC_CACHE_DIR" \
OAC_NODE_BIN="$HOST_NODE24" \
GO_BIN="$GO_BIN" \
bash scripts/install-mode-a.sh

OCI_HOST_DIR="$(readlink -f "$MSB_OCI_IMAGE_DIR")"
NM_HOST_DIR="$(readlink -f "$ANTHROPIC_NODE_MODULES")"
PW_ROOT_HOST="$(dirname "$(dirname "$(readlink -f "$PLAYWRIGHT_DIR")")")"
CHR_REAL="$(readlink -f "$CHROMIUM_EXE")"
CHR_CACHE_HOST="$(dirname "$(dirname "$(dirname "$CHR_REAL")")")"
CHR_REL="${CHR_REAL#"$CHR_CACHE_HOST/"}"

ENV_ARGS=()
if [ -f "$OAC_PROXY_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_PROXY_ENV")")
fi

echo "=== G6.4 Step 2: SDK + MicroSandbox KVM Multiagent, Outcomes, Budgets & Playwright UI ==="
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
      rm -rf "$INSTALL_DIR/msb-home" "$INSTALL_DIR/data" 2>/dev/null || true
    }
    trap cleanup_inner EXIT

    tar -cf - -C /w0/images/node22-oci . | \
      MSB_HOME="$INSTALL_DIR/msb-home" LD_LIBRARY_PATH="$INSTALL_DIR/msb-home/lib" \
      "$INSTALL_DIR/msb-home/bin/msb" load -t node:22-bookworm-slim
    touch "$INSTALL_DIR/msb-home/cache/.image-loaded"

    "$INSTALL_DIR/bin/oac-ctl" start
    "$INSTALL_DIR/bin/oac-ctl" status
    "$INSTALL_DIR/bin/oac-ctl" health

    if ! OAC_BASE_URL=http://127.0.0.1:18094 "$CONTAINER_NODE_BIN" /work/scripts/g6/multiagent-acceptance.mjs; then
      echo "--- oac-server.log ---" >&2
      "$INSTALL_DIR/bin/oac-ctl" logs 150 >&2 || true
      exit 1
    fi
  '

echo "=== G6.4 Multiagent Acceptance Suite PASSED ==="
