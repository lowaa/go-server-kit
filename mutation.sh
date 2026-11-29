#!/usr/bin/env bash
# Mutation testing, ratcheted: [--prune|--rebaseline] [--packages=./a,./b]. Slow: CI runs it weekly.
# The script is go-quality's, at the version tools/go.mod pins.
set -euo pipefail
exec "$(dirname "${BASH_SOURCE[0]}")/tools/goquality.sh" mutation "$@"
