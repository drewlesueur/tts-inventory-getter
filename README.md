# Inventory Scraper Service (Go)

Production-oriented scraper service for dealership inventory extraction.

## Stack
- Go 1.22+
- net/http API
- `chromedp` rendering with HTTP fallback parser
- SQLite for run result persistence
- Dockerized for Linux

## Architecture
- `cmd/server/main.go`: service bootstrap, graceful shutdown, daily scrape cron
- `internal/api`: HTTP handlers/middleware
- `internal/scrape`: browser render, parsing strategies, normalization, detail image fetch, retry, dedupe
- `internal/discovery`: Codex/OpenAI-driven selector discovery
- `internal/inventoryapi`: client for upstream inventory API (scheduled URL list + inventory upserts)
- `internal/config`: env + site config loader (with in-memory cache for discovered configs)
- `internal/store`: SQLite scrape result persistence
- `internal/auth`: API key and optional HMAC middleware
- `internal/metrics`: Prometheus metrics
- `configs/sites/*.yaml`: per-dealership scrape configs

Saved site YAML templates do not expire. Discovery runs only when no template exists for the requested URL; an existing template remains active until it is explicitly updated or deleted.

## API

NHTSA VIN lookups and PDF reports use the same authenticated service: see [NHTSA API, operation, retention, and verification](NHTSA.md).

### Hosted HTTPS (DevTracker #15122)

Use `https://inventory.demoesign.com` for Getter. The existing `cmd/image-proxy` process serves all three hostnames on ports 443 and 80 through `golang.org/x/crypto/acme/autocert`. It sends only the inventory hostname's `/healthz` and `/v1/` requests to `127.0.0.1:8080`. The API checks the private service key. Metrics stay local. If supplying manual certificates instead of autocert, include all three hostnames.

1. Point all three names at this host. Keep the existing writable `data/image-proxy-certs` directory across restarts. Restart the **existing** proxy from the repository root with `./start-https-proxy.sh` or a binary built from that package. Keep ports 80 and 443 accessible. Verify the certificate and `curl --fail https://inventory.demoesign.com/healthz` with normal certificate checking. Check a photo on each dealership hostname as well.
2. Coordinate the cutover with TapToSign and worker operators. Replace any previously exposed service key with a private value shared by Getter (`SERVICE_KEY`), TapToSign (`SCRAPE_SERVICE_KEY`) and authorized workers. The public proxy rejects the example key. Set `SCRAPE_SERVICE_BASE_URL` and worker `CLOUD_URL` to `https://inventory.demoesign.com`. Set `INVENTORY_API_BASE_URL` to the HTTPS TapToSign origin for scheduled callbacks. Check any external NHTSA clients and monitoring before retiring direct HTTP access.
3. Run Getter locally on port 8080. Source deployments default to `LISTEN_HOST=127.0.0.1`. Compose publishes only to host loopback. The proxy runs on the host separately from Compose. Restrict external port 8080 at the firewall. Confirm an authenticated preview, download, local upload and scheduled import against the intended dealership. If rollback is needed, keep the TLS proxy and private key in place and roll back the API and client releases together.

No database or certificate-cache migration is required. The HTTP endpoint is not a redirect target for old clients. Update non-bundled clients before cutover so their first request is already encrypted.

### Deploy Inventory Getter on production (tmux)

SSH to `root@54.244.74.98` (`inventory.demoesign.com`). The API runs from
`/root/tts-inventory-getter` in the dedicated tmux session **`inventory-getter`**,
window **`server`**, on `127.0.0.1:8080`. Keep these names across releases.
Use Git to identify the revision. The HTTPS proxy runs separately on ports
80 and 443. Leave it running during API deployments.

#### Inspect the running service

```bash
ssh root@54.244.74.98
cd /root/tts-inventory-getter
tmux list-panes -t inventory-getter:server -F '#{pane_pid} #{pane_current_command} #{pane_current_path}'
ss -ltnp 'sport = :8080'
curl -fsS http://127.0.0.1:8080/healthz
tail -n 50 data/production.log
```

To attach read-only, run `tmux attach-session -r -t inventory-getter`.
Detach with **Ctrl-b**, then **d**. The launcher redirects output to
`data/production.log`, so a quiet pane is normal.

#### Prepare the release

Run the following blocks in the same Bash shell on the host. Stop on any
error. Confirm the checkout is on `main` with no tracked edits. If recovering
from a detached rollback, switch back to `main` after reviewing the changes.
Keep the existing `.env`, SQLite database, scripts and Python environment.
`data/production-python` should contain the absolute path to the working
Python executable on one line. The launcher also accepts `PYTHON_BIN` when
that file is absent.

```bash
git status --short --branch
git fetch origin main
release=$(git rev-parse FETCH_HEAD)
git log --oneline HEAD.."$release"
git diff --name-status HEAD "$release" -- configs/sites scripts start-production.sh
comm -12 <(git ls-files --others --exclude-standard configs/sites | sort) \
         <(git ls-tree -r --name-only "$release" configs/sites | sort)
```

Check that `release` is the intended merge from `origin/main`. The last command lists untracked
dealer templates that the release will start tracking. Back up the running
binary and live templates before changing the checkout.

```bash
umask 077
backup=$(mktemp -d "$PWD/data/release-XXXXXXXX")
echo "Rollback directory $backup"
git rev-parse HEAD > "$backup/revision"
pid=$(tmux display-message -p -t inventory-getter:server '#{pane_pid}')
test "$(readlink "/proc/$pid/exe")" = "$PWD/bin/inventory-server"
cp -p "/proc/$pid/exe" "$backup/inventory-server"
cp -a configs/sites "$backup/sites"
```

For each collision, compare the live file with the incoming template.
For example, the Mesa template in release `9c40f16` replaces a discovered
location page with the Mesa inventory listing. Run this example only if the
path appeared above. A diff exit code of 1 means the files differ.

```bash
file=configs/sites/urlkey_dXJsOjp3d3cuY2FjdHVzamFja3NhdXRvLmNvbS9sb2NhdGlvbnMvbWVzYQ.yaml
git show "$release:$file" | diff -u "$file" -
```

If the incoming version should take over, move just that file aside with
`mv "$file" "$backup/"`. Preserve unrelated discovered templates. If the
live version contains required changes, reconcile those before proceeding.

#### Build and restart the API

Choose a quiet period between scheduled runs. The running process can read
scripts and templates from the checkout during the update. Fast-forward to
the reviewed commit and build offline before stopping the old process.
If the build fails, restore the checkout and any moved files as described
below while leaving the old process running.

```bash
git merge --ff-only "$release" && test "$(git rev-parse HEAD)" = "$release" &&
  ./start-production.sh --build-only
```

Confirm the listener on port 8080 still has the recorded PID. Send SIGTERM
to that process for graceful shutdown. The launcher uses `exec`, so the
single-pane session normally exits with the server.

```bash
printf 'Expected server PID %s\n' "$pid"
ss -ltnp 'sport = :8080'
test "$(tmux display-message -p -t inventory-getter:server '#{pane_pid}')" = "$pid" &&
  ss -ltnp 'sport = :8080' | grep -F "pid=$pid," &&
  kill -TERM "$pid"
```

Wait until `tmux ls` shows the session is gone and port 8080 is free. Start
one instance from the repository root. The launcher rebuilds with the Go
cache and starts the server. Allow a brief interruption during restart.

```bash
tmux new-session -d -s inventory-getter -n server -c "$PWD" 'exec ./start-production.sh'
tail -n 50 data/production.log
curl -fsS --retry 10 --retry-connrefused --retry-delay 1 http://127.0.0.1:8080/healthz
curl -fsS https://inventory.demoesign.com/healthz
```

Repeat the pane and listener checks. Verify an authenticated inventory
preview for an affected dealer and compare its VINs and count with the site.
Check the next scheduled run for import errors. A health check alone only
confirms that the API responds.

#### Roll back

If the new server is running, repeat the PID and listener checks with its
**new** PID and gracefully stop only that process. Use the recorded
`backup` directory. Check for tracked edits before switching revisions.

```bash
git status --short --branch
git switch --detach "$(cat "$backup/revision")"
```

Restore only templates moved aside during this release. For the Mesa
example, run `cp -an "$backup/$(basename "$file")" configs/sites/` and check
that the restored file matches the backup. The complete pre-release copy is in `$backup/sites/`.
Leave the live database, secrets and certificates in place. If the old
process is still running after a failed build, leave it up. Otherwise repeat
the build, tmux start and verification steps at the restored revision.
The saved `$backup/inventory-server` is the previous executable for recovery
if rebuilding is unavailable. The launcher normally rebuilds before starting.

For a separate proxy release, use `./start-https-proxy.sh --build-only` before
restarting the existing proxy with `./start-https-proxy.sh`. Preserve
`data/image-proxy-certs`, inspect `data/https-proxy.log` and verify both
HTTPS hostnames. The original image launcher delegates to this proxy.

### Incredible Auto Sales image proxy

The standalone `cmd/image-proxy` serves HTTPS on
`images.incredibleautosalesbountiful.com` and
`images.incredibleautosalesclearfield.com`. To generate a proxy URL for a photo
from the `ImageList` column of `Incredible_Auto_Sales.csv`, replace the
`https://content.homenetiol.com/` prefix with
`https://images.incredibleautosalesbountiful.com/homenet-images/` for Bountiful or
`https://images.incredibleautosalesclearfield.com/homenet-images/` for Clearfield. Keep the
escaped path and query string. The existing `/carsforsale-images/<cdn>/`
route serves CarsForSale photos. TapToSign downloads and parses the FTP feed.
Its importer must build these proxy URLs for the photo fields it publishes.

### `POST /v1/scrape/once`
Successful results are cached by dealership and normalized source URL for 24 hours. Requests during that window return the completed cached result without starting another live scrape. The client-provided `idempotencyKey` does not change the cache identity.

Request:
```json
{
  "dealershipId": "txtcharlie",
  "sourceUrl": "https://www.txtcharlie.com/inventory/",
  "idempotencyKey": "run-2026-04-30",
  "options": {
    "runTimeoutSec": 240,
    "browserStrategy": "playwright_first",
    "enableAIEnrichment": true
  }
}
```

Additional scrape options:
- `browserStrategy`: `playwright_first` (default) or `rod_first`
- `enableAIEnrichment`: when true and `OPENAI_API_KEY` is set, fills missing vehicle fields via structured OpenAI output

Per-item response now includes additive aliases for UI mapping:
- `dealerId`, `website`, `vehicleListPrice`, `photoURLs`, `stock`, `style`
- Existing fields (`stockId`, `price`, `images`, `primaryImage`, etc.) are unchanged

### `GET /v1/results/:resultId`
Returns persisted scrape result (status, items, errors) from SQLite.

### `DELETE /v1/results`
Clears every row in the `scrape_results` table and all cached products, including the 24-hour scrape-once cache. Requires `X-Service-Key`. The next scrape-once request performs a live scrape.

### `POST /v1/scrape/daily-upsert`
Manual trigger for the same full inventory upsert pipeline used by the daily cron. Requires `X-Service-Key`.

Response:
```json
{ "status": "accepted", "job": "daily-upsert", "jobId": "..." }
```

`POST /v1/manual-load/daily-upsert` and `POST /v1/cron/daily-upsert` are also supported as aliases.

### `GET /healthz`
Liveness.

### `POST /v1/scrape/discover-flow`
When Codex discovery mode is enabled, fetches/rendered page HTML and proposes extraction config.

Request:
```json
{
  "dealershipId": "txtcharlie",
  "sourceUrl": "https://www.txtcharlie.com/inventory/"
}
```

Response:
```json
{
  "status": "ok",
  "proposedConfig": {
    "name": "txtcharlie",
    "baseUrl": "https://www.txtcharlie.com/inventory/",
    "listPage": {
      "cardSelector": ".vehicle-card",
      "titleSelector": "h2",
      "urlSelector": "a[href*='inventory']",
      "stockSelector": ".stock",
      "priceSelector": ".price",
      "mileageSelector": ".mileage",
      "imageSelector": "img"
    },
    "detailPage": { "imageSelectors": [".gallery img"] },
    "regex": { "stock": ["(?i)stock..."], "vin": ["\\b([A-HJ-NPR-Z0-9]{17})\\b"] }
  }
}
```

## Error Model
All API errors return:
```json
{ "status":"error", "error": { "code":"...", "message":"..." } }
```

## Security
- Required `X-Service-Key`
- Optional HMAC (`X-Request-Timestamp`, `X-Signature`)
- Request body size limit
- Per-IP rate limiting

## Scheduled Scrape Flow
Scheduled jobs are toggled by their `ENABLE_*` flags:

**1. Daily inventory upsert** (`ENABLE_DAILY_UPSERT_CRON`, `DAILY_UPSERT_CRON_SPEC`, default `@daily`)
1. `GET <INVENTORY_API_BASE_URL>/api/inventory/sources` with `X-Service-Key` -> expects `{ "data": { "items": [{accountID, dealershipId, url, ftp_sync, scrape_sync, spreadsheetUrl, spreadsheet_sync, inventorySyncFrequencyMinutes}, ...] } }` (legacy `data` arrays are also accepted).
2. Reuses that one response for all daily work; it does not fetch the account list again.
3. If `spreadsheet_sync: true` and its schedule is daily, calls `POST <INVENTORY_API_BASE_URL>/api/inventory/sync`.
4. If an eligible entry has `ftp_sync: true`, calls the same protected inventory sync API.
5. If an eligible entry has `scrape_sync: true`, loads its URL-keyed site config and runs `ScrapeOnce`.
6. For scraped items with a `stockId`, calls `POST <INVENTORY_API_BASE_URL>/upsertAccountInventory`.

If `scrape_sync` is omitted by an older upstream API response, the scheduler keeps the previous behavior and scrapes the entry. `ftp_sync` must be explicitly true to run FTP/source sync.

Spreadsheet pulls are daily only and are handled by `DAILY_UPSERT_CRON_SPEC` together with FTP/source and scrape work.

Example upsert request:
```bash
curl -X POST 'http://localhost:PORT/upsertAccountInventory' \
  -H 'Content-Type: application/json' \
  -H 'X-Service-Key: replace-with-strong-key' \
  -d '{"accountID":"SALESPERSON_ID","dealershipId":"DEALERSHIP_ID","items":[{"stockId":"STK-1001","vin":"1HGCM82633A123456","year":"2024","make":"Honda","model":"Accord","style":"Sedan","price":"28995","mileage":"12500","color":"Black","primaryImage":"https://example.com/images/accord-1.jpg","images":["https://example.com/images/accord-1.jpg","https://example.com/images/accord-2.jpg"],"website":"https://example.com/inventory/accord"}]}'
```

**2. Weekly inventory upsert** (`ENABLE_WEEKLY_UPSERT_CRON`, `WEEKLY_UPSERT_CRON_SPEC`, default Sunday at 02:00)
Uses the same full inventory upsert pipeline for weekly entries (`scrapeFrequencyMinutes: 10080`, or `schedule.type: weekly` when frequency is absent).

**3. Idempotency clear** (`ENABLE_IDEMPOTENCY_CLEAR_CRON`, `IDEMPOTENCY_CLEAR_CRON_SPEC`, default `@daily`)
Wipes the idempotency-key -> result mapping so old keys can be reused. Result rows themselves are kept (still queryable by `resultId`).

Each per-dealership scrape is also persisted to SQLite for inspection via `GET /v1/results/:resultId`.

## Config
Copy `.env.example` to `.env`.

Key vars:
- `SERVICE_KEY`
- `SQLITE_PATH` (default `data/scraper_results.db`)
- `ENABLE_HMAC`, `HMAC_SECRET`
- `DEFAULT_RUN_TIMEOUT_SEC`, `SCRAPE_CONCURRENCY`
- `ENABLE_DAILY_UPSERT_CRON` + `DAILY_UPSERT_CRON_SPEC` (default `@daily`) - full inventory upsert for daily sources
- `ENABLE_WEEKLY_UPSERT_CRON` + `WEEKLY_UPSERT_CRON_SPEC` (default Sunday at 02:00) - full inventory upsert for weekly sources
- `ENABLE_IDEMPOTENCY_CLEAR_CRON` + `IDEMPOTENCY_CLEAR_CRON_SPEC` (default `@daily`) - clears idempotency-key -> result mapping
- `INVENTORY_API_BASE_URL` (default `http://localhost`)
- `ERROR_LOG_PATH` (default `data/errors.log`) — error-level (and above) log entries are appended here in JSON
- `ENABLE_CODEX_DISCOVERY`, `OPENAI_API_KEY`, `OPENAI_MODEL`

## Codex Discovery Mode
Set these in `.env`:
```env
ENABLE_CODEX_DISCOVERY=true
OPENAI_API_KEY=sk-...
OPENAI_MODEL=gpt-4.1-mini
```

Then call:
```bash
curl -X POST http://localhost:8080/v1/scrape/discover-flow \
  -H "Content-Type: application/json" \
  -H "X-Service-Key: replace-with-strong-key" \
  -d '{"dealershipId":"txtcharlie","sourceUrl":"https://www.txtcharlie.com/inventory/"}'
```

Discovered configs are cached in-process memory (not written to YAML); they are lost on restart and re-discovered on the next request.

## Site Adapters
Riverton Acura's `/new-vehicles/` and `/used-vehicles/` templates use its public Cars Commerce API
instead of browser-rendered cards. The `carsCommerce` configuration supplies
the dealer CCID, public website search key, and the page's vehicle types. The New
template uses `vehicleType: New`; the Used template uses `vehicleTypes` to include
both `Used` and `Certified Used`, matching the website's pre-owned page.
The adapter preserves those defaults when the URL omits refinements, allows
explicit type refinements to narrow that page's inventory, accepts the verified
`idx=year_high_to_low` sort, and rejects conflicting or unsupported refinements
rather than importing a broader inventory. It checks every returned type,
vehicle identity and page count before returning items. Only templates with
`carsCommerce` configured use this path; other sites retain their existing flow.

Add new YAML under `configs/sites/<dealer>.yaml`:
- list selectors (`cardSelector`, title/url/price etc.)
- detail page image selectors
- regex fallback patterns
- pagination/infinite-scroll hints

## Run
### Local
```bash
go mod tidy
go test ./...
go run ./cmd/server
```

### Python runtime and browser concurrency

Provision the pinned Linux x86-64 Python 3.12 runtime before starting the
service. Use a new absolute path outside the checkout or under ignored `data/`.

```bash
./scripts/prepare-python-runtime.sh /path/to/new-runtime
```

The script installs only the pinned wheels and checks requirements and imports.
Browser assets are provisioned separately. The service does not install Python
packages or browser assets at startup. Set `PYTHON_BIN` to the verified absolute
`bin/python` path. Interpreter selection prefers an executable override, then
a project `.venv` with `pyvenv.cfg`, then system Python. Check the two Python
fetcher startup log entries for the selected interpreter.

Inventory and NHTSA browser launches and CDP operations share a single slot
per Unix account and
shared `/tmp` on the host. Go and Python acquire it at the browser boundary.
HTTP-only work is outside the slot. A waiter gives up after 10 seconds or when
its job is cancelled. `SCRAPE_CONCURRENCY` still controls inline detail workers
per job. It does not increase browser capacity. Independent users, isolated
`/tmp` mounts, and unmanaged browsers do not share this slot.

The lock file is `/tmp/tts-scraper-browser-<uid>/browser.lock`. An interrupted
holder can leave a PID marker that blocks further browser work. To recover,
quiesce all participating launchers, verify that no related browser or driver
process remains, then truncate the existing file as the scraper account while
holding its exclusive lock. Keep the inode in place. Local process-group
cleanup does not provide cgroup containment for arbitrary detached commands.

For a rollout, stage the binary and matching Python scripts together, retain
the prior binary, scripts, interpreter and configuration, and validate the
candidate against isolated fixtures first. Confirm sandbox-enabled local
checks before using Playwright or direct Chrome on the host. With approval,
replace the running release and set the candidate interpreter override, then
verify the startup logs and one bounded scrape. Roll back by restoring the
previous binary and scripts as a set and restoring the prior interpreter
override before restarting. Keep the original venv and browser assets until
rollback is no longer needed.

### Generic Any-Site Scrape (Rod + Goquery + OpenAI Structured Output)
This repo now includes `cmd/scrapeany`, a generic command to scrape almost any website with:
- Browser render: `rod` (headless Chromium)
- DOM candidate extraction: `goquery`
- AI normalization: OpenAI Responses API with `json_schema` output

Install dependency once:
```bash
go get github.com/go-rod/rod@latest
```

Run:
```bash
OPENAI_API_KEY=sk-... \
OPENAI_MODEL=gpt-5 \
go run ./cmd/scrapeany -url "https://example.com"
```

Optional flags:
- `-timeout 60s`
- `-max-candidates 200`

### Docker
```bash
docker compose up --build
```
# tts-inventory-getter


## Dealership outcome history (DevTracker #12824)

Scrape and inventory-import outcomes are reported separately to the configured
TapToSign API at `POST /api/inventory/activity`, using the existing service key.
Deploy the TapToSign receiver before deploying this service change. The receiver
keeps the latest 50 events per dealership and exposes them in Inventory Status.
No migration or rewrite of existing scrape results or cached inventory is needed.

Reports identify scheduled, manual, signup or other service activity and include
the source, times, vehicle count and error summary. Cached results are labelled
as cached; an empty cache is a failure. An unreadable import acknowledgement or
network failure is unconfirmed, since the write may already have completed.
New import metadata shares an event ID with TapToSign's own saved outcome, so
its confirmed result can replace an earlier unconfirmed report without duplicates.
Older TapToSign versions ignore these extra request fields.

Reporting is bounded to three seconds and fails open: a failed history request
is logged without failing a successful scrape or import. There is no durable
retry queue for reports when TapToSign is unavailable. Historical results are
not backfilled into the new history.

## TapToSign Windows download (DevTracker #15122 and #15116)

TapToSign requests a generic Windows x64 build with authenticated `GET /v1/scrape/windows`. Only TapToSign adds the dealership, URL, origin and signed download timestamp. It relays client configuration and inventory uploads through authenticated `POST /v1/scrape/windows`. Use a private `SERVICE_KEY` matching TapToSign's `SCRAPE_SERVICE_KEY` and HTTPS between hosts. Deploy Getter before TapToSign.

* Version 1.1.0 pulls up to two saved pages sequentially on one schedule. Each URL has a separate signed grant and cache entry. A failed page does not prevent the other pull. Existing downloads keep their original page while it remains configured. Download and launch a new copy to pick up URL changes. Deploy the updated Getter service and matching Windows template before enabling two-page downloads in TapToSign. The service advertises support with `X-TTS-Windows-Pages: 2`.
* The Windows GUI displays the embedded pages, offers Pull Now and a saved pull frequency (six hours by default), and can start minimized at Windows sign-in for the current user. Close minimizes the window. Quit stops the client. Sign-in startup copies the personalized EXE into the user's local app data folder. Treat both copies as credentials. Launching a replacement download asks the open copy for the same dealership and issuing server to quit, then waits up to 30 seconds for it to exit. Other dealership profiles continue running. A duplicate sign-in launch leaves the existing instance alone. During a pull, Pull Now becomes Stop Pull. Stopping cancels the current work and leaves the saved frequency in effect. An upload already received by the server cannot be recalled. Older single-run clients still work.
* Deploy the server together with the updated client source and restart Getter so the on-demand compiler uses the Windows GUI linker flag. The current TapToSign signature format remains compatible.
* Starting the server in the repository root enables on-demand builds. Provision Go and the existing module dependencies first. Each request uses the local Go build cache, a private temporary directory and a four-minute limit including queue time. One build runs at a time. Build failures appear in the Getter log.
* Docker builds the template in the builder stage and sets `WINDOWS_GETTER_TEMPLATE` to the resulting executable. Rebuild the image to pick up client and scraper changes. Standalone deployments without source or Go may set this variable to the absolute path of a trusted generic build from the same release.
* Uploads use a dealership-scoped key in the existing SQLite cache. No schema migration is needed. The normal preview and scheduled import paths can read the uploaded vehicles. The client does not authorize removal of missing vehicles.
* When Scrape Sync is enabled, the authenticated TapToSign relay supplies
  its signed download origin as `X-TTS-Sync-Origin`. After caching, Getter immediately
  sends the items to the configured inventory API's `/upsertAccountInventory`
  only if the origins match. Missing opt-in keeps the existing cache-only
  behavior. An unconfirmed import returns `upserted: false` alongside the
  saved count. The normal scheduled sync can still use the cached vehicles.
