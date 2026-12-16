#!/usr/bin/env bash
# The oac command alone, for a machine that uses a server installed elsewhere.
# One function called on the last line, so a cut-off download never runs partway.
main() {
set -euo pipefail
curl -fsSL https://openagentcore.dev/install.sh | bash -s -- --cli "$@"
}
main "$@"
