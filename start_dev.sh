#!/usr/bin/env bash
set -euo pipefail

# Wails 2.13 needs Go 1.26's export format; current mautrix also needs JSON v2.
# Keep both settings local to this process (do not change `go env -w`).
export GOTOOLCHAIN=go1.26.6
export GOEXPERIMENT="${GOEXPERIMENT:+${GOEXPERIMENT},}jsonv2"
exec wails dev "$@"
