#!/usr/bin/env bash
# Lints this library's schema and regenerates its Go (gen, internal/gen).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
buf=(go run github.com/bufbuild/buf/cmd/buf@v1.75.0)
"${buf[@]}" lint
"${buf[@]}" generate
