#!/usr/bin/env bash
# The coverage ratchet: [--prune|--rebaseline].
# The script is go-quality's, at the version tools/go.mod pins.
set -euo pipefail
exec "$(dirname "${BASH_SOURCE[0]}")/tools/goquality.sh" quality "$@"
