#!/usr/bin/env bash
# govulncheck and gitleaks, report-only; SARIF to SCAN_REPORT_DIR (default security-reports/).
# The script is go-quality's, at the version tools/go.mod pins.
set -euo pipefail
exec "$(dirname "${BASH_SOURCE[0]}")/tools/goquality.sh" scan "$@"
