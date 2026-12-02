#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
export GOWORK="$PWD/go.work"

if [[ -f "$GOWORK" ]]; then
  go work use . ./pgxdriver ./oteltabula ./benchmarks
else
  go work init . ./pgxdriver ./oteltabula ./benchmarks
  go work edit -go=1.26.0
fi

module=github.com/0xJean/tabula
for child in pgxdriver oteltabula benchmarks; do
  version=$(go mod edit -json "$child/go.mod" | jq -er --arg m "$module" '.Require[] | select(.Path == $m) | .Version')
  go work edit "-replace=$module@$version=."
done
