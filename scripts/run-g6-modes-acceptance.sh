#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$PWD"

GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-$HOME/.config/openagentcore/images/node22-oci}"
OAC_PROXY_ENV="${OAC_PROXY_ENV:-$HOME/.config/openagentcore/proxy.env}"
MYSQL_PW_FILE="${OAC_TEST_MYSQL_PW_FILE:-$HOME/.config/openagentcore/mysql-test.pw}"
ACCEPT_DB="${OAC_G6_MODES_ACCEPT_DB:-oac_g6_modes_accept}"
BROWSER_IMAGE="${OAC_G6_EXT_BROWSER_IMAGE:-oac-g6-ext-browser:local}"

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
MYSQL_DSN="root:${MYSQL_PW_VAL}@tcp(127.0.0.1:33306)/${ACCEPT_DB}?parseTime=true&multiStatements=true"
INSTALL_DIR="/tmp/oac-g6-modes-clean-$$"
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

echo "=== G6.6 Step 1: Install oac-server + Build standalone oac-dispatcher into $INSTALL_DIR ==="
OAC_INSTALL_DIR="$INSTALL_DIR" \
OAC_SANDBOX_PROVIDER="microsandbox" \
OAC_MYSQL_DSN="$MYSQL_DSN" \
OAC_MSB_IMAGE="node:22-bookworm-slim" \
OAC_CACHE_DIR="$OAC_CACHE_DIR" \
OAC_NODE_BIN="$HOST_NODE24" \
GO_BIN="$GO_BIN" \
bash scripts/install-mode-a.sh

OCI_HOST_DIR="$(readlink -f "$MSB_OCI_IMAGE_DIR")"
ENV_ARGS=()
if [ -f "$OAC_PROXY_ENV" ]; then
  ENV_ARGS+=(--env-file "$(readlink -f "$OAC_PROXY_ENV")")
fi

echo "=== G6.6 Step 2: Live MicroSandbox KVM (Mode C 3-Tier, Mode D Edge VPC, Prometheus Metrics & OTLP Traces) ==="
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
  -e "SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt" \
  -e "INSTALL_DIR=$INSTALL_DIR" \
  -e "OAC_MYSQL_DSN=$MYSQL_DSN" \
  -e "CONTAINER_NODE_BIN=$HOST_NODE24" \
  -w "$INSTALL_DIR" \
  "$BROWSER_IMAGE" \
  bash -c '
    set -euo pipefail
    for h in 127.0.0.1 localhost HOST_GATEWAY; do
      case ",${NO_PROXY:-}," in *",$h,"*) ;; *) export NO_PROXY="${NO_PROXY:+${NO_PROXY},}$h" ;; esac
      case ",${no_proxy:-}," in *",$h,"*) ;; *) export no_proxy="${no_proxy:+${no_proxy},}$h" ;; esac
    done

    tar -cf - -C /w0/images/node22-oci . | \
      MSB_HOME="$INSTALL_DIR/msb-home" LD_LIBRARY_PATH="$INSTALL_DIR/msb-home/lib" \
      "$INSTALL_DIR/msb-home/bin/msb" load -t node:22-bookworm-slim
    touch "$INSTALL_DIR/msb-home/cache/.image-loaded"

    "$CONTAINER_NODE_BIN" /work/scripts/g6/modes-acceptance.mjs
  '

echo "=== G6.6 Modes & Observability Acceptance Suite PASSED ==="
