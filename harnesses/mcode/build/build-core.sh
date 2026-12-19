#!/usr/bin/env bash
# Builds the MiniMax Code engine core from the tag core.lock.json pins into <out-dir>, verified
# against the lock. The tag is checked out into <checkout-dir>, which is reused when it is already
# at the locked commit.
#   harnesses/mcode/build/build-core.sh <checkout-dir> <out-dir>
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
lock="$here/../core.lock.json"
checkout=$1 out=$2
tag=$(node -p 'require(process.argv[1]).tag' "$lock")
commit=$(node -p 'require(process.argv[1]).commit' "$lock")
if [ "$(git -C "$checkout" rev-parse HEAD 2>/dev/null)" != "$commit" ]; then
  for try in 1 2 3; do
    rm -rf "$checkout"
    timeout 180 git clone --depth 1 --branch "$tag" https://github.com/MiniMax-AI/minimax-code "$checkout" && break
    [ "$try" = 3 ] && exit 1
    sleep 20
  done
  test "$(git -C "$checkout" rev-parse HEAD)" = "$commit"
fi
(cd "$checkout" && npx -y pnpm@9.12.0 install --frozen-lockfile --ignore-scripts --filter '@mavis/harness...' --filter minimax-code)
node "$here/build-core.mjs" "$checkout" "$out" "$lock"
