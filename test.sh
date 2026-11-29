#!/usr/bin/env bash
# Lint, then go vet and go test -race: what CI's test job runs. Arguments go to `go test`, e.g. -run TestX.
# The script is go-quality's, at the version tools/go.mod pins.
set -euo pipefail
exec "$(dirname "${BASH_SOURCE[0]}")/tools/goquality.sh" test "$@"
