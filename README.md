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

### Incredible Auto Sales image proxy

The standalone `cmd/image-proxy` serves HTTPS on
`images.incredibleautosalesbountiful.com`. To generate a proxy URL for a photo
from the `ImageList` column of `Incredible_Auto_Sales.csv`, replace the
`https://content.homenetiol.com/` prefix with
`https://images.incredibleautosalesbountiful.com/homenet-images/`. Keep the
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
