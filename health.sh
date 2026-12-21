#!/usr/bin/env bash
# The repo health report, report-only: [--out DIR] [--window-days N].
# The script is go-quality's, at the version tools/go.mod pins.
set -euo pipefail
exec "$(dirname "${BASH_SOURCE[0]}")/tools/goquality.sh" health "$@"
