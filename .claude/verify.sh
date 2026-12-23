#!/usr/bin/env bash
# Project verification gate, run by ~/.claude/hooks/verify.sh from the repo root.
# Must not write into the working tree: the caller fingerprints it before and after.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

step() { printf '== %s\n' "$*"; }

step "tools"
missing=""
for c in go bash jq shellcheck; do
  command -v "$c" >/dev/null 2>&1 || missing="$missing $c"
done
if [ -n "$missing" ]; then
  echo "verify: missing:$missing (see Development in README.md)" >&2
  exit 1
fi

step "gofmt"
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  printf 'gofmt: these files need formatting:\n%s\n' "$unformatted" >&2
  exit 1
fi

step "go vet"
go vet ./...

step "go build"
go build ./...

step "go mod tidy -diff"
go mod tidy -diff

step "go test -race"
CGO_ENABLED=1 go test -race -count=1 ./...

step "shellcheck"
for f in internal/bootstrap/bootstrap.sh internal/bootstrap/recipe.sh internal/bootstrap/virtax.sh internal/bootstrap/identity.sh internal/bootstrap/reconnect.sh scripts/e2e-incus.sh scripts/measure-bake.sh scripts/virtax-lab/guest.sh scripts/virtax-lab/four.sh scripts/virtax-lab/bigdb.sh scripts/virtax-lab/identity.sh .claude/verify.sh; do
  if [ -f "$f" ]; then
    shellcheck -s bash "$f"
  elif [ "$f" = internal/bootstrap/bootstrap.sh ] && [ -d internal/bootstrap ]; then
    echo "shellcheck: $f is missing" >&2
    exit 1
  fi
done
# install.sh runs with any POSIX sh (curl … | sh), not bash.
shellcheck -s sh install.sh

step "staticcheck"
if command -v staticcheck >/dev/null 2>&1; then
  staticcheck ./...
else
  echo "staticcheck: not on PATH, skipped"
fi

step "govulncheck"
if command -v govulncheck >/dev/null 2>&1; then
  govulncheck ./...
else
  echo "govulncheck: not on PATH, skipped"
fi

echo "verify: all checks passed"
