#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "$0")"
umask 077
export PATH="$PATH:/usr/local/go/bin"
export GOTOOLCHAIN=local GOPROXY=off GOWORK=off GOSUMDB=off
mkdir -p bin data
go build -mod=readonly -o bin/https-proxy ./cmd/image-proxy
if [[ ${1:-} == --build-only ]]; then exit 0; fi
echo "Starting HTTPS proxy. See data/https-proxy.log"
exec bin/https-proxy >>data/https-proxy.log 2>&1
