#!/usr/bin/env bash
# Build the lab driver (Go, standard library only) into the run folder the containers mount.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/lab.env"
cd "$here/driver"
gofmt -l . | sed 's/^/gofmt: /'
go vet ./...
CGO_ENABLED=0 go build -trimpath -o "$R/ctl/driver" .
ls -l "$R/ctl/driver" | awk '{print "built", $5, "bytes"}'
