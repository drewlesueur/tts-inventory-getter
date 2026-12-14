#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "$0")"
umask 077
export PATH="$PATH:/usr/local/go/bin"
export GOTOOLCHAIN=local GOPROXY=off GOWORK=off GOSUMDB=off
# Retain the repaired interpreter across source upgrades without recreating it.
if [[ -f data/production-python ]]; then
    export PYTHON_BIN="$(<data/production-python)"
fi
[[ -x "${PYTHON_BIN:-}" ]] || { echo "Set PYTHON_BIN or save its absolute path in data/production-python" >&2; exit 1; }
[[ -s .env && -s data/scraper_results.db && -d configs/sites ]]
export BRAVE_CDP_URL= SITE_CONFIGS_DIR="$PWD/configs/sites"
export FETCH_SCRIPT_PATH="$PWD/scripts/fetch_page.py" DETAIL_SCRIPT_PATH="$PWD/scripts/fetch_details.py"
export LISTEN_HOST=127.0.0.1 PORT=8080 SQLITE_PATH="$PWD/data/scraper_results.db"
mkdir -p bin
go build -mod=readonly -o bin/inventory-server ./cmd/server
if [[ ${1:-} == --build-only ]]; then exit 0; fi
echo "Starting Inventory Getter. See data/production.log"
exec bin/inventory-server >>data/production.log 2>&1
