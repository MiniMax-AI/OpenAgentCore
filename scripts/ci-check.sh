#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
REPO_ROOT="$PWD"

GO_BIN="${GO_BIN:-$(command -v go || echo "$HOME/sdk/go/bin/go")}"
PNPM_BIN="${PNPM_BIN:-$(command -v pnpm || true)}"

TMP_BIN="$(mktemp -d /tmp/oac-ci-bin-XXXXXX)"
cleanup() {
  rm -rf "$TMP_BIN"
}
trap cleanup EXIT

echo "[1/5] Architecture dependency gate: cmd/oac-dispatcher zero-MySQL check..."
if "$GO_BIN" list -deps ./cmd/oac-dispatcher | grep -E 'go-sql-driver/mysql|internal/store'; then
  echo "FAIL: cmd/oac-dispatcher must not depend on internal/store or go-sql-driver/mysql" >&2
  exit 1
fi

echo "[2/5] Go vet & builds (default + -tags microsandbox)..."
"$GO_BIN" vet ./...
"$GO_BIN" build ./...
"$GO_BIN" build -tags microsandbox -o "$TMP_BIN/oac-server" ./cmd/oac-server
"$GO_BIN" build -tags microsandbox -o "$TMP_BIN/oac-dispatcher" ./cmd/oac-dispatcher

if [ -n "$PNPM_BIN" ] && [ -d apps/ma-console/node_modules ]; then
  echo "[3/5] Console UI typecheck & build..."
  "$PNPM_BIN" --dir apps/ma-console typecheck
  "$PNPM_BIN" --dir apps/ma-console build
elif [ -n "${OAC_REQUIRE_CONSOLE_BUILD:-}" ]; then
  echo "FAIL: pnpm or apps/ma-console/node_modules missing" >&2
  exit 1
else
  echo "[3/5] Skipping Console build (node_modules not installed; set OAC_REQUIRE_CONSOLE_BUILD=1 to require)"
fi

echo "[4/5] Deploy compose & CI workflow YAML validation..."
python3 - <<'PY'
import glob, sys
try:
    import yaml
except ImportError:
    print("PyYAML not installed; skipping YAML parse check")
    sys.exit(0)

paths = sorted(glob.glob("deploy/mode-*/docker-compose*.yml") + glob.glob("deploy/observability/*.yml") + glob.glob("deploy/observability/*.yaml") + glob.glob(".github/workflows/*.yml"))
for p in paths:
    with open(p, "r", encoding="utf-8") as f:
        data = yaml.safe_load(f)
    if not isinstance(data, dict):
        raise SystemExit(f"Invalid YAML object in {p}")
    print(f"  YAML OK: {p}")
PY

echo "[5/5] Tracked repository hygiene, secret scan & harness versions..."
TRACKED_FILES="$({ git ls-files; git ls-files --others --exclude-standard; } | sort -u | grep -v '^go\.sum$' || true)"
if [ -n "$TRACKED_FILES" ]; then
  if echo "$TRACKED_FILES" | tr '\n' '\0' | xargs -0 grep -n -E '(/home/[a-z][a-z0-9._-]+/|/Users/[a-zA-Z0-9._-]+/)' 2>/dev/null; then
    echo "FAIL: Hardcoded local user home path detected in tracked files" >&2
    exit 1
  fi
  NON_TEST_TRACKED="$(echo "$TRACKED_FILES" | grep -vE '(_test\.go$|^internal/telemetry/log\.go$|^scripts/ci-check\.sh$)' || true)"
  if [ -n "$NON_TEST_TRACKED" ]; then
    if echo "$NON_TEST_TRACKED" | tr '\n' '\0' | xargs -0 grep -n -E '(BEGIN [A-Z ]*PRIVATE KEY|sk-ant-api[0-9]{2}-|ghp_[A-Za-z0-9]{30,})' 2>/dev/null; then
      echo "FAIL: Potential credential or private key literal detected in tracked files" >&2
      exit 1
    fi
  fi
  if [ -n "${OAC_FORBIDDEN_TERMS_FILE:-}" ] && [ -f "$OAC_FORBIDDEN_TERMS_FILE" ]; then
    if echo "$TRACKED_FILES" | tr '\n' '\0' | xargs -0 grep -n -F -f "$OAC_FORBIDDEN_TERMS_FILE" 2>/dev/null; then
      echo "FAIL: Forbidden internal term matched in tracked files" >&2
      exit 1
    fi
  fi
fi

python3 scripts/check-harness-versions.py

echo "CI_CHECKS_PASSED"
