#!/usr/bin/env bash
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$REPO_ROOT"

RAW_INSTALL_DIR="${OAC_INSTALL_DIR:-$REPO_ROOT/dist/mode-a}"
mkdir -p "$RAW_INSTALL_DIR"
INSTALL_DIR="$(cd "$RAW_INSTALL_DIR" && pwd)"

SANDBOX_PROVIDER="${OAC_SANDBOX_PROVIDER:-microsandbox}"
OAC_ADDR="${OAC_ADDR:-127.0.0.1:8080}"
OAC_RPC_ADDR="${OAC_RPC_ADDR:-127.0.0.1:8081}"
OAC_WORKER_ADDR="${OAC_WORKER_ADDR:-:8082}"
OAC_WORKER_PUBLIC_URL="${OAC_WORKER_PUBLIC_URL:-}"
# config.env is written once and keeps the DSN. Without OAC_MYSQL_DSN it is the MySQL of
# deploy/mode-a/docker-compose.mysql.yml, with the root password that file was started with.
OAC_MYSQL_DSN="${OAC_MYSQL_DSN:-}"
if [ -z "$OAC_MYSQL_DSN" ] && [ ! -f "$INSTALL_DIR/config.env" ]; then
  if [ -z "${OAC_MYSQL_ROOT_PASSWORD:-}" ] && [ -f deploy/mode-a/.env ]; then
    # shellcheck disable=SC1091
    . deploy/mode-a/.env
  fi
  : "${OAC_MYSQL_ROOT_PASSWORD:?set OAC_MYSQL_DSN, or OAC_MYSQL_ROOT_PASSWORD in deploy/mode-a/.env for the MySQL of deploy/mode-a/docker-compose.mysql.yml}"
  OAC_MYSQL_DSN="root:${OAC_MYSQL_ROOT_PASSWORD}@tcp(127.0.0.1:${OAC_MYSQL_PORT:-33306})/${OAC_MYSQL_DATABASE:-oac}"
fi
# A microVM starts from the core image of this checkout's release, which has what an agent's
# tools need (bash and rg for the mcode engine's grep and glob, Node.js, Python, git).
RELEASE_TAG="$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null || true)"
OAC_MSB_IMAGE="${OAC_MSB_IMAGE:-${RELEASE_TAG:+ghcr.io/minimax-ai/openagentcore/core:$RELEASE_TAG}}"
if [ "$SANDBOX_PROVIDER" = "microsandbox" ] && [ -z "$OAC_MSB_IMAGE" ]; then
  echo "no release tag in this checkout to name the sandbox image by (git fetch --tags, or set OAC_MSB_IMAGE)" >&2
  exit 1
fi
OAC_CACHE_DIR="${OAC_CACHE_DIR:-$HOME/.oac/cache}"
MSB_OCI_IMAGE_DIR="${MSB_OCI_IMAGE_DIR:-}"

GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
if [ -z "$GO_BIN" ] || [ ! -x "$GO_BIN" ]; then
  echo "Go binary not found (set GO_BIN)" >&2
  exit 1
fi

NODE_BIN="${OAC_NODE_BIN:-}"
if [ -z "$NODE_BIN" ] && command -v fnm >/dev/null 2>&1; then
  NODE_BIN="$(fnm exec --using=24 which node 2>/dev/null || true)"
fi
if [ -z "$NODE_BIN" ]; then
  NODE_BIN="$(command -v node || true)"
fi
if [ -z "$NODE_BIN" ] || [ ! -x "$NODE_BIN" ]; then
  echo "Node >=22 binary not found (set OAC_NODE_BIN)" >&2
  exit 1
fi

PNPM_BIN="${PNPM_BIN:-$(command -v pnpm || true)}"
if [ -z "$PNPM_BIN" ]; then
  echo "pnpm not found (required to build apps/ma-console)" >&2
  exit 1
fi

CREATED_VENDOR=0
cleanup() {
  if [ "$CREATED_VENDOR" = "1" ]; then
    rm -rf "$REPO_ROOT/vendor"
  fi
}
trap cleanup EXIT

# 1. Build Console SPA (apps/ma-console) first so esbuild is also available if needed.
echo "[1/5] Building Console SPA (apps/ma-console)..."
(
  cd apps/ma-console
  if [ ! -d node_modules ]; then
    "$PNPM_BIN" install --prefer-offline
  fi
  "$PNPM_BIN" typecheck
  "$PNPM_BIN" build
)

# 2. Build the builtin harness's worker bundle if missing or any source is newer than dist/worker.bundle.mjs.
WORKER_STALE=0
BUNDLE_PATH="harnesses/builtin/dist/worker.bundle.mjs"
if [ ! -f "$BUNDLE_PATH" ]; then
  WORKER_STALE=1
else
  for wf in harnesses/builtin/worker.mjs harnesses/builtin/build.mjs harnesses/builtin/runtime/*.mjs; do
    if [ "$wf" -nt "$BUNDLE_PATH" ]; then
      WORKER_STALE=1
      break
    fi
  done
fi
if [ "$WORKER_STALE" -eq 1 ]; then
  if [ -z "${ESBUILD_PATH:-}" ] && [ -d "$REPO_ROOT/apps/ma-console/node_modules" ]; then
    ESBUILD_CAND="$(find "$REPO_ROOT/apps/ma-console/node_modules" -maxdepth 4 -path '*/node_modules/esbuild/lib/main.js' 2>/dev/null | head -n 1 || true)"
    if [ -n "$ESBUILD_CAND" ]; then
      export ESBUILD_PATH="$(dirname "$(dirname "$ESBUILD_CAND")")"
    fi
  fi
  echo "[2/5] Building the builtin harness's worker bundle..."
  (cd harnesses/builtin && "$NODE_BIN" build.mjs)
else
  echo "[2/5] Using existing $BUNDLE_PATH"
fi

# 2b. Build the mcode engine's core from the MiniMax Code tag core.lock.json pins, as the image
# and CI build it, unless the core in the checkout already matches the lock.
LOCK=harnesses/mcode/core.lock.json
if ! "$NODE_BIN" -e '
  const fs = require("fs"), crypto = require("crypto");
  const lock = JSON.parse(fs.readFileSync(process.argv[1], "utf8"));
  for (const [f, sha] of Object.entries(lock.files)) {
    const p = "harnesses/mcode/core/" + f;
    if (!fs.existsSync(p) || crypto.createHash("sha256").update(fs.readFileSync(p)).digest("hex") !== sha) process.exit(1);
  }' "$LOCK"; then
  MCODE_TAG="$("$NODE_BIN" -p "require('./$LOCK').tag")"
  MCODE_COMMIT="$("$NODE_BIN" -p "require('./$LOCK').commit")"
  MCODE_CHECKOUT="$OAC_CACHE_DIR/minimax-code-$MCODE_COMMIT"
  if [ "$(git -C "$MCODE_CHECKOUT" rev-parse HEAD 2>/dev/null)" != "$MCODE_COMMIT" ]; then
    rm -rf "$MCODE_CHECKOUT"
    git clone --depth 1 --branch "$MCODE_TAG" https://github.com/MiniMax-AI/minimax-code "$MCODE_CHECKOUT"
    test "$(git -C "$MCODE_CHECKOUT" rev-parse HEAD)" = "$MCODE_COMMIT"
  fi
  echo "[2/5] Building the mcode engine core ($MCODE_TAG)..."
  (cd "$MCODE_CHECKOUT" && PATH="$(dirname "$NODE_BIN"):$PATH" npx -y pnpm@9.12.0 install --frozen-lockfile --ignore-scripts --filter '@mavis/harness...' --filter minimax-code)
  "$NODE_BIN" harnesses/mcode/build/build-core.mjs "$MCODE_CHECKOUT" harnesses/mcode/core "$LOCK"
else
  echo "[2/5] Using the mcode engine core in harnesses/mcode/core"
fi

# 3. Build oac-server binary.
mkdir -p "$INSTALL_DIR/bin" "$INSTALL_DIR/data" "$INSTALL_DIR/console" "$INSTALL_DIR/harnesses/builtin/dist"
chmod 700 "$INSTALL_DIR/data"

echo "[3/5] Building oac-server (sandbox_provider=$SANDBOX_PROVIDER)..."
if [ "$SANDBOX_PROVIDER" = "microsandbox" ]; then
  FFI_CACHE="${OAC_FFI_CACHE:-$OAC_CACHE_DIR/58869ddc47834229cfecbffae9fdcb8e3a832a40b8b9719f9c21d3315b652659.so}"
  EXPECTED_SHA="58869ddc47834229cfecbffae9fdcb8e3a832a40b8b9719f9c21d3315b652659"
  if [ ! -f "$FFI_CACHE" ]; then
    echo "MicroSandbox FFI library not found at $FFI_CACHE (set OAC_CACHE_DIR or OAC_FFI_CACHE)" >&2
    exit 1
  fi
  ACTUAL_SHA="$(sha256sum "$FFI_CACHE" | awk '{print $1}')"
  if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
    echo "FFI sha256 mismatch: $ACTUAL_SHA != $EXPECTED_SHA" >&2
    exit 1
  fi
  if [ ! -d "$REPO_ROOT/vendor" ]; then
    CREATED_VENDOR=1
  fi
  "$GO_BIN" mod vendor
  FFI_TARGET="$(find vendor -path '*/internal/bundle/bundles/libmicrosandbox_go_ffi-linux-amd64.so' | head -n 1)"
  if [ -z "$FFI_TARGET" ]; then
    echo "missing FFI target inside vendor/" >&2
    exit 1
  fi
  cp "$FFI_CACHE" "$FFI_TARGET"
  chmod 755 "$FFI_TARGET"
  CGO_ENABLED=1 "$GO_BIN" build -mod=vendor -tags microsandbox -o "$INSTALL_DIR/bin/oac-server.new" ./cmd/oac-server && mv -f "$INSTALL_DIR/bin/oac-server.new" "$INSTALL_DIR/bin/oac-server"
  CGO_ENABLED=1 "$GO_BIN" build -mod=vendor -tags microsandbox -o "$INSTALL_DIR/bin/oac-dispatcher.new" ./cmd/oac-dispatcher && mv -f "$INSTALL_DIR/bin/oac-dispatcher.new" "$INSTALL_DIR/bin/oac-dispatcher"
else
  "$GO_BIN" build -o "$INSTALL_DIR/bin/oac-server.new" ./cmd/oac-server && mv -f "$INSTALL_DIR/bin/oac-server.new" "$INSTALL_DIR/bin/oac-server"
  "$GO_BIN" build -o "$INSTALL_DIR/bin/oac-dispatcher.new" ./cmd/oac-dispatcher && mv -f "$INSTALL_DIR/bin/oac-dispatcher.new" "$INSTALL_DIR/bin/oac-dispatcher"
fi

# 4. Stage Console UI, Harness artifacts, and Mode-A control script.
echo "[4/5] Staging Console assets, harness runtime, and oac-ctl..."
rm -rf "$INSTALL_DIR/console.new" "$INSTALL_DIR/console.old"
cp -r "$REPO_ROOT/apps/ma-console/dist" "$INSTALL_DIR/console.new"
if [ -d "$INSTALL_DIR/console" ]; then
  mv "$INSTALL_DIR/console" "$INSTALL_DIR/console.old"
fi
mv "$INSTALL_DIR/console.new" "$INSTALL_DIR/console"
rm -rf "$INSTALL_DIR/console.old"

cp "$REPO_ROOT/harnesses/builtin/driver.mjs" "$INSTALL_DIR/harnesses/builtin/driver.mjs"
cp "$REPO_ROOT/harnesses/builtin/web-fetch.mjs" "$INSTALL_DIR/harnesses/builtin/web-fetch.mjs"
cp "$REPO_ROOT/harnesses/builtin/package.json" "$INSTALL_DIR/harnesses/builtin/package.json"
cp "$REPO_ROOT/harnesses/builtin/dist/worker.bundle.mjs" "$INSTALL_DIR/harnesses/builtin/dist/worker.bundle.mjs"
rm -rf "$INSTALL_DIR/harnesses/builtin/runtime" "$INSTALL_DIR/harnesses/builtin/node_modules"
cp -r "$REPO_ROOT/harnesses/builtin/runtime" "$INSTALL_DIR/harnesses/builtin/runtime"
rm -rf "$INSTALL_DIR/harnesses/mcode"
cp -r "$REPO_ROOT/harnesses/mcode" "$INSTALL_DIR/harnesses/mcode"
rm -rf "$INSTALL_DIR/harnesses/mcode/node_modules"
cp "$REPO_ROOT/harnesses/harnesses.json" "$INSTALL_DIR/harnesses/harnesses.json"
"$INSTALL_DIR/bin/oac-server" -seal-harness-manifest "$INSTALL_DIR/harnesses/harnesses.json"

cp "$REPO_ROOT/deploy/mode-a/oac-mode-a.sh" "$INSTALL_DIR/bin/oac-ctl"
chmod 755 "$INSTALL_DIR/bin/oac-ctl" "$INSTALL_DIR/bin/oac-server" "$INSTALL_DIR/bin/oac-dispatcher"

# 5. Stage MicroSandbox runtime (when enabled) and initialize config.env once.
if [ "$SANDBOX_PROVIDER" = "microsandbox" ]; then
  echo "[5/5] Staging MicroSandbox runtime..."
  MSB_ARCHIVE="${OAC_MSB_ARCHIVE:-$OAC_CACHE_DIR/microsandbox-oac-v0.8.5-1-linux-x86_64.tar.gz}"
  if [ ! -f "$MSB_ARCHIVE" ]; then
    echo "MicroSandbox runtime archive not found at $MSB_ARCHIVE" >&2
    exit 1
  fi
  MSB_HOME_LOCAL="$INSTALL_DIR/msb-home"
  mkdir -p "$MSB_HOME_LOCAL/bin" "$MSB_HOME_LOCAL/lib" "$MSB_HOME_LOCAL/cache" "$MSB_HOME_LOCAL/db" "$MSB_HOME_LOCAL/run" "$MSB_HOME_LOCAL/sandboxes" "$MSB_HOME_LOCAL/volumes"
  tar -xzf "$MSB_ARCHIVE" -C "$MSB_HOME_LOCAL/bin" msb
  tar -xzf "$MSB_ARCHIVE" -C "$MSB_HOME_LOCAL/lib" libkrunfw.so.5.6.1
  chmod 755 "$MSB_HOME_LOCAL/bin/msb" "$MSB_HOME_LOCAL/lib/libkrunfw.so.5.6.1"
  ln -sf libkrunfw.so.5.6.1 "$MSB_HOME_LOCAL/lib/libkrunfw.so.5"
  ln -sf libkrunfw.so.5 "$MSB_HOME_LOCAL/lib/libkrunfw.so"

  if [ -n "$MSB_OCI_IMAGE_DIR" ] && [ -d "$MSB_OCI_IMAGE_DIR" ] && [ ! -f "$MSB_HOME_LOCAL/cache/.image-loaded" ]; then
    tar -cf - -C "$MSB_OCI_IMAGE_DIR" . | \
      MSB_HOME="$MSB_HOME_LOCAL" LD_LIBRARY_PATH="$MSB_HOME_LOCAL/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" \
      "$MSB_HOME_LOCAL/bin/msb" load -t "$OAC_MSB_IMAGE"
    touch "$MSB_HOME_LOCAL/cache/.image-loaded"
  fi
else
  echo "[5/5] Skipping MicroSandbox staging (sandbox_provider=$SANDBOX_PROVIDER)"
fi

if [ ! -f "$INSTALL_DIR/config.env" ]; then
  if [ -z "$OAC_WORKER_PUBLIC_URL" ] && [ "$SANDBOX_PROVIDER" = "microsandbox" ]; then
    WORKER_PORT="${OAC_WORKER_ADDR##*:}"
    OAC_WORKER_PUBLIC_URL="http://HOST_GATEWAY:${WORKER_PORT}/rpc"
  fi
  {
    printf 'OAC_ADDR=%q\n' "$OAC_ADDR"
    printf 'OAC_RPC_ADDR=%q\n' "$OAC_RPC_ADDR"
    printf 'OAC_WORKER_ADDR=%q\n' "$OAC_WORKER_ADDR"
    printf 'OAC_WORKER_PUBLIC_URL=%q\n' "$OAC_WORKER_PUBLIC_URL"
    printf 'OAC_MYSQL_DSN=%q\n' "$OAC_MYSQL_DSN"
    printf 'OAC_SANDBOX_PROVIDER=%q\n' "$SANDBOX_PROVIDER"
    printf 'OAC_MSB_HOME=%q\n' "${INSTALL_DIR}/msb-home"
    printf 'OAC_MSB_IMAGE=%q\n' "$OAC_MSB_IMAGE"
    printf 'OAC_MSB_PROXY=%q\n' "${OAC_MSB_PROXY:-}"
    printf 'OAC_NODE_BIN=%q\n' "$NODE_BIN"
    printf 'OAC_DATA_DIR=%q\n' "${INSTALL_DIR}/data"
    printf 'OAC_CONSOLE_DIR=%q\n' "${INSTALL_DIR}/console"
    printf 'OAC_HARNESS_MANIFEST=%q\n' "${INSTALL_DIR}/harnesses/harnesses.json"
    printf 'NODE_USE_ENV_PROXY=%q\n' "${NODE_USE_ENV_PROXY:-1}"
  } > "$INSTALL_DIR/config.env"
  chmod 600 "$INSTALL_DIR/config.env"
fi
# oac-ctl sets the harness that agents naming none run with, unless config.env does. The
# line this script wrote there before named that harness by its former id.
sed -i '/^OAC_DEFAULT_HARNESS=minimax-code$/d' "$INSTALL_DIR/config.env"
# The sandbox image this script wrote before has no rg. One left at that default moves on.
if [ -n "$OAC_MSB_IMAGE" ]; then
  sed -i "s|^OAC_MSB_IMAGE=node:22-bookworm-slim\$|OAC_MSB_IMAGE=$OAC_MSB_IMAGE|" "$INSTALL_DIR/config.env"
fi

echo "Mode-A installation complete at: $INSTALL_DIR"
echo "  Control CLI : $INSTALL_DIR/bin/oac-ctl {start|stop|restart|status|health|logs}"
echo "  Console URL : http://${OAC_ADDR}/ma/"
