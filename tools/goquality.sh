#!/usr/bin/env bash
# Runs one of go-quality's scripts on this repo: the version tools/go.mod
# pins, or a local checkout named by GOQUALITY_DIR when changing both at once.
#
#   tools/goquality.sh test|quality|mutation|scan|health [ARGS...]
set -euo pipefail

case "${1:-}" in
  test | quality | mutation | scan | health) ;;
  *)
    echo "usage: tools/goquality.sh test|quality|mutation|scan|health [ARGS...]" >&2
    exit 2
    ;;
esac
gq="${GOQUALITY_DIR:-}"
# Resolved before the cd, so a path relative to where it was run works.
[[ -z "${gq}" ]] || gq="$(realpath "${gq}")"
cd "$(dirname "${BASH_SOURCE[0]}")/.."

if [[ -z "${gq}" ]]; then
  # list -m reports the directory only once the module is downloaded.
  GOWORK=off go -C tools mod download github.com/lowaa/go-quality
  gq="$(GOWORK=off go -C tools list -m -f '{{.Dir}}' github.com/lowaa/go-quality)"
fi
script="$1"
shift
exec bash "${gq}/scripts/${script}.sh" "$@"
