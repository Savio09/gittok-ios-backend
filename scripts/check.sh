#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
# CI and local checks share the same entry point; no live credentials are needed.
if [[ -n "$(gofmt -l cmd internal)" ]]; then
  echo 'Go formatting differs; run gofmt on the reported files:' >&2
  gofmt -l cmd internal >&2
  exit 1
fi
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s scripts/source_index -p 'test_*.py'
go mod verify
go vet ./...
go test -race ./...
go build ./...
