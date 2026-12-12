#!/bin/sh
# Builds and starts P.I.B.U. for your current system (for development).
set -e
cd "$(dirname "$0")/.."
[ -n "$SKIP_TIDY" ] || go mod tidy
d=dist/dev; mkdir -p "$d/pibu-data/ui"; cp ui/* "$d/pibu-data/ui/"
go build -o "$d/pibu" ./cmd/pibu
exec "$d/pibu"
