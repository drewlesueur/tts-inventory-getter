# NHTSA VIN lookup service

The existing Go server runs these jobs automatically using its installed Playwright/Chromium library and SQLite database. No Codex, model call, new dependency, separate queue service, or inventory-discovery step is involved.

Configured local base URL: `http://localhost:8080`. The endpoints share the existing service host, port, `X-Service-Key`, optional HMAC, body limit, and rate limiter. An external/public base URL is not configured by this change.

## API contract

All requests require `X-Service-Key`. Read requests additionally require `X-Dealership-Id` matching the job's dealership. This scopes reads and idempotency; the existing shared service key remains a trusted backend credential with access to all dealerships. It is not a per-dealership identity token and must not be exposed to dealership clients.

`POST /v1/nhtsa/lookups`

```json
{"vin":"1FMUK7DHXSGA27345","dealershipId":"example-dealer","idempotencyKey":"lookup-2026-10-13-001"}
```

New jobs return HTTP 202:

```json
{"resultId":"f7ef52df-167d-4822-b01f-6eb00fe0a081","status":"pending"}
```

The VIN is trimmed and uppercased; it must have 17 characters excluding I, O, Q. Dealer and idempotency values are trimmed, case-sensitive, and limited to 160 bytes. Unknown JSON fields are rejected. If supplied on POST, `X-Dealership-Id` must match the body. The same dealer/key and normalized VIN returns the original ID and current status, including completed/failed jobs; a different VIN returns HTTP 409 `IDEMPOTENCY_CONFLICT`. Different dealerships can use the same key independently. Use a new key for an intentional fresh lookup or retry.

`GET /v1/nhtsa/lookups/{resultId}` with `X-Dealership-Id` returns:

```json
{"resultId":"...","status":"running","vin":"1FMUK7DHXSGA27345","dealershipId":"example-dealer","lookupDate":"2026-10-13T20:00:00Z"}
```

Statuses: `pending`, `running`, `completed`, `failed`. `lookupDate` is the UTC start of the actual browser attempt and is null while pending. Failures also contain `error: {"code":"ACCESS_BLOCKED","message":"..."}`. IDs match `[A-Za-z0-9_-]{1,160}`; generated IDs are UUIDs. A missing/wrong dealership returns 400/404 respectively.

`GET /v1/nhtsa/lookups/{resultId}/pdf` with `X-Dealership-Id` returns raw bytes, `Content-Type: application/pdf`, attachment filename, and `Cache-Control: no-store`. It returns 409 `PDF_NOT_READY` for pending, running, or failed jobs; errors never yield a zero-recall PDF.

Other errors use the existing `{ "status":"error", "error":{"code":"...","message":"..."} }` envelope. Malformed VIN: 400 `INVALID_VIN`; missing/bad key: 401; queue capacity: 503 `QUEUE_FULL`. Browser failures include `ACCESS_BLOCKED`, `UNSUPPORTED_VIN`, `LOOKUP_FAILED`, `RESULT_NOT_LOADED`, `INCOMPLETE_RESULT`, `LOOKUP_TIMEOUT`, `PDF_FAILED`, and `PDF_TOO_LARGE`.

## Browser and print behavior

Each attempt launches the installed full Chromium with a standard Linux Chrome user agent matching its version and an en-US locale, then opens `https://www.nhtsa.gov/recalls`, fills `#ymm-vin-recalls-search-input`, and clicks Search in that input's form. It waits for a visible result container that contains the exact VIN, vehicle information, recall refresh date, and an explicit unrepaired-recall count. Input values, FAQ example text, hidden templates, and year/make/model recall search results do not establish success.

The adapter expands detail controls in the verified result. For nonzero counts it requires campaign IDs and visible recall risk/remedy content; incomplete or changed results fail closed. It captures the rendered result and NHTSA limitations into a print-only report, adds the UTC lookup timestamp/source URL, and uses Chromium `page.pdf()`. Navigation/promotions are excluded from the print report. Ordinary screen content stays intact. Long text wraps with readable typography and flowing page breaks. A valid zero-recall result also produces a PDF. PDFs must be strictly less than 20,000,000 bytes.

There is no CAPTCHA solving, stealth mode, proxy rotation, alternate recall API, or year/make/model fallback. NHTSA blocking access is an explicit failed lookup.

## Operations and retention

- One active NHTSA browser lookup per SQLite database, across service instances; at most 100 pending/running jobs.
- Two-minute attempt timeout; browser navigation 30 seconds, result wait 60 seconds; browser closes in `finally`, including SIGTERM cleanup. Go allows five seconds for process shutdown.
- Jobs are committed before acceptance and survive server restarts. A running job abandoned for five minutes is marked `WORKER_INTERRUPTED`; pending jobs resume automatically.
- Completed/failed records, PDF blobs, and their idempotency keys are deleted seven days after job creation by the worker maintenance loop. SQLite can retain freed pages until normal database maintenance; this is logical retention, not secure erasure. After expiry the key can create a new job.
- Inventory cache deletion and daily inventory idempotency clearing do not erase lookup jobs.
- Worker persistence/maintenance failures go to the existing logger. There is no automatic retry of blocked or unsupported lookups.
- Start through the existing `go run ./cmd/server` / service startup. Node, the existing Playwright package, and its already-provisioned Chromium must be available from the repository working directory. Startup installs no dependencies.

## Verification

Commands:

```sh
GOCACHE=/tmp/nhtsa-go-cache go test ./...
node --test internal/scrape/nhtsa.browser.test.js
# Optional: one normal live lookup; never retries around a denial.
NHTSA_LIVE_VIN=1FMUK7DHXSGA27345 go test ./internal/scrape -run '^TestNHTSALive$' -v
```

API/storage tests cover authentication, malformed VIN, duplicate/conflicting keys, dealership isolation, job concurrency, persistence across reopen, interruption recovery, retention, queue capacity, PDF byte delivery, and blocked failure status. Chromium fixture tests cover explicit zero/open recall results, expanding long details, missing/wrong/hidden result evidence, unsupported VINs, access denial, service errors, incomplete recall details, print-only filtering, and horizontal overflow. Fixture PDFs and print-layout screenshots are written under `/tmp/nhtsa-fixture-*`.

Verification results: the full `go test ./...` suite and Chromium fixture suite passed. Text extraction from the generated PDFs confirmed the required VIN, vehicle, refresh date, count, timestamp, source, limitations, and all long recall detail text. The zero-recall fixture was one page / 28,701 bytes; the two-recall fixture was six pages / 44,943 bytes. Print-layout screenshots were inspected and horizontal overflow checks passed.

Live verification on October 13, 2026: the box's normal Chromium navigation to NHTSA returned **Access Denied before the VIN form loaded**. Consequently neither the user-provided zero-recall VINs (`1FMUK7DHXSGA27345`, `1FMCU9GDXJUD24965`) nor a public-inventory open-recall VIN has been confirmed by this implementation. No bounded VIN search was attempted after access was denied. The result adapter is fixture-tested but its selectors/text patterns and successful PDFs still require validation against live VIN results when NHTSA permits ordinary access. Fixture output is not a real vehicle recall report.

Deployment verification: the server was restarted in its existing `inventory-getter:0.0` tmux pane and passed `/healthz` on port 8080. An authenticated POST for `1FMUK7DHXSGA27345` returned pending job `f729b836-a070-45c4-ba82-3cd7927aeb05`; its automatic browser attempt at `2026-10-13T20:34:26Z` failed with `ACCESS_BLOCKED` / HTTP 403. GET returned that explicit failure and `/pdf` returned 409. Live authentication, invalid-VIN rejection, duplicate-ID reuse, conflicting-input rejection, and dealership isolation checks passed.

Follow-up verification: using full Chromium 148 with its matching standard Chrome user agent loaded the recalls page with HTTP 200. Normal form submissions for both supplied VINs displayed “An unknown error occurred.” The observed browser request to `api.nhtsa.gov/vinLookupWeb` returned HTTP 400 with an empty body, while `vehicles/byVinProxy` returned HTTP 200. Vehicle decoding is not proof of a VIN-specific recall result. The adapter now uses this browser configuration, recognizes the observed lookup error, and distinguishes passive reCAPTCHA branding from an actual challenge. The cause of the recall endpoint's 400 response is unconfirmed; it is reported as `LOOKUP_FAILED`, not zero recalls or an assumed CAPTCHA failure. Successful live zero/open-recall PDFs remain unverified.

The bounded follow-up used three normal form submissions in total (both supplied VINs, then the second VIN in non-headless Chromium under existing Xvfb). Non-headless Chromium produced the same HTTP 400 recall lookup failure. No further VIN searches or request/token modifications were attempted.

## Saved diagnostic evidence for TapToSign

These authenticated endpoints only read a locally saved, manually redacted evidence pair. They never start a browser, create a job, call NHTSA, or run Codex:

| Method/path | Success response |
| --- | --- |
| `GET /v1/nhtsa/diagnostics/latest` | `200 application/json`, saved diagnostic object |
| `GET /v1/nhtsa/diagnostics/latest/screenshot` | `200 image/png`, raw screenshot bytes |

Use the existing reachable scraping-service base URL and send `X-Service-Key` with the existing service key from TapToSign's server-side secret store. No dealership header, VIN, body, or query parameters are needed. Suggested TapToSign configuration names are `SCRAPING_SERVICE_BASE_URL` and `SCRAPING_SERVICE_KEY`; these are client configuration, not new server settings. Keep the key server-side: it is the existing service credential and also authorizes existing service APIs. Use HTTPS for remote requests.

If the existing service has `ENABLE_HMAC=true`, also send `X-Request-Timestamp` (current Unix seconds) and `X-Signature` (lowercase hex HMAC-SHA256 of the timestamp string with the existing HMAC secret; GET has no body).

Responses include `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `X-Evidence-Captured-At`, `Last-Modified`, and a SHA-256 ETag. HEAD is supported. Missing/invalid authentication returns 401; query parameters return 400; missing evidence returns 404 `EVIDENCE_NOT_FOUND`; unreviewed, changed, oversized, or invalid evidence returns 503 `EVIDENCE_UNAVAILABLE`. POST is not supported. Existing rate limits apply.

Server setting: `NHTSA_DIAGNOSTICS_DIR=data/nhtsa-diagnostics` (default, relative to service working directory). Directory contains `latest.json`, `latest.png`, and `manifest.json`, with directory mode 0700 and file mode 0600. JSON is limited to 256 KiB, PNG to 8 MiB, manifest to 4 KiB. Files must be regular files, not symlinks. The manifest specifies version 1, capture timestamp, `redactionReviewed: true`, and `jsonSha256`/`screenshotSha256` hashes. Both artifacts are verified on every retrieval. Keep this directory writable only by trusted operators; the manifest records operator review, not automatic secret detection.

Publishing replacement evidence is a local operator action: remove cookies, credentials, token values, and URL queries/fragments/userinfo; review all text and visible screenshot content and strip screenshot metadata if necessary. Only after review, publish both files and their new manifest hashes. Never copy raw traces into this directory or mark them reviewed automatically. Updates may briefly return 503 until the whole pair matches; consumers should use capture timestamps to detect a replacement between separate GETs. There is no upload, refresh, or lookup option on these endpoints.

Retention: the single latest reviewed pair remains until explicitly replaced or removed by an operator, independently of the lookup jobs' seven-day retention. No historical versions are exposed.

The initial evidence pair was captured on 2026-10-13 at 21:07:37.996 UTC for VIN `1FMUK7DHXSGA27345`. It records the controlled lookup's empty HTTP 400 response and visible unknown-error message, **not a successful recall result**. JSON contains field-presence metadata but no key/token values, credential/cookie values, or URL queries. The reviewed PNG contains only standard image chunks and no text metadata. Publishing and retrieving this evidence does not make another lookup attempt.

Evidence endpoint verification: `go test ./internal/api ./internal/config ./cmd/server` passed, including exact-byte retrieval with no scraper/store configured, repeated GETs, authentication, HMAC, HEAD, method/query rejection, and fail-closed behavior for changed/unreviewed/missing/oversized/symlink files. The deployed service on port 8080 passed its healthcheck. Both live endpoints returned the exact saved files (7,020-byte JSON and 1,466,961-byte PNG), missing authentication returned 401, and a refresh query returned 400. The NHTSA job count remained 1 before and after retrieval. HMAC is currently disabled on this deployment. No lookup was made for this change.

## Manual two-file agent bridge

All routes below require the existing `X-Service-Key`. Existing optional HMAC also applies: sign timestamp plus raw request body (empty for GET). The deployment currently has HMAC disabled. Use the existing scraping-service base URL, server-side credentials, and HTTPS remotely. No query parameters, filenames, commands, or execution options are accepted. Responses use `Cache-Control: no-store`. Nothing invokes Codex, watches files for execution, or executes message contents.

### API contract

`PUT /v1/nhtsa/agent-note`: `Content-Type: text/plain; charset=utf-8`, body is the complete new instruction, at most **8,192 UTF-8 bytes**. Empty text is allowed. Replaces the previous instruction atomically and assigns a fresh UUID, even for identical text. Returns `200 application/json`:

```json
{"success":true,"messageId":"<UUID>","bytes":42,"updatedAt":"2026-10-13T23:00:00.123Z"}
```

A new ID immediately makes any previous reply pending from the API's perspective; the old response file can remain on disk but its text is never returned for a different ID. No response reset or second write is required, avoiding a two-file transaction. Concurrent writes use last-replacement-wins semantics. PUT returns 413 for oversized bodies, 415 for incorrect media type, 400 for invalid UTF-8/query parameters, or 500 for a write failure. Rejected writes preserve the existing instruction.

`GET /v1/nhtsa/agent-note`: returns the original instruction as `text/plain; charset=utf-8`, with `X-Message-Id: <UUID>`. The on-disk envelope is not returned by this endpoint.

`GET /v1/nhtsa/agent-response`: returns `200 application/json` for the current instruction:

```json
{"messageId":"<current instruction UUID>","status":"pending","response":""}
```

After a matching response is published:

```json
{"messageId":"<current instruction UUID>","status":"completed","response":"complete response text"}
```

Missing or mismatched replies yield pending; stale reply text is never returned. Matching empty response text is a completed empty answer. With no instruction, GET returns 404 `NOTE_NOT_FOUND`. Invalid/unreadable instruction files return 503 `NOTE_UNAVAILABLE`; malformed response files return 503 `INVALID_RESPONSE`; decoded response text over **65,536 UTF-8 bytes** returns 503 `RESPONSE_TOO_LARGE`. Unreadable or excessively large encoded files return 503 `RESPONSE_UNAVAILABLE`. Nothing is silently truncated. Invalid credentials return 401. There is no HTTP write endpoint for responses. Consumers should compare the returned messageId to their PUT result because another sender can replace the current instruction.

### Exact files and manual workflow

Only these two persistent files are used, outside any public web directory:

- `/root/tts-inventory-getter/diagnostics/taptosign-agent-note.txt`
- `/root/tts-inventory-getter/diagnostics/lightsail-agent-response.txt`

Despite the `.txt` suffix, both contain a UTF-8 JSON object. Instruction format, written by the API:

```json
{"messageId":"<UUID>","message":"complete instruction text"}
```

Response format, written by manually invoked Codex:

```json
{"messageId":"<UUID from the instruction being answered>","response":"complete response text"}
```

Adnan manually invokes Codex in the project, tells it to read the instruction envelope, retain its messageId, and replace the fixed response file with the complete answer in this format. Never label an older answer with a newer instruction ID. Before publishing, redact credentials, cookies, CAPTCHA tokens, and token-bearing URLs from the answer. The response file is a trusted publication boundary: the API validates format/size/correlation, not arbitrary text for secrets. Do not copy raw credential files or traces into either file. Request/response bodies and keys are not logged by these handlers.

Publish responses atomically: serialize the entire envelope as UTF-8 JSON, verify decoded response text is at most 65,536 bytes, create a mode-0600 temporary file in the same diagnostics directory, write/sync/close it, then rename it over `lightsail-agent-response.txt`. Do not append or edit the destination in place. The temporary file is removed on failure; it is not a separate persistent response file. The directory is mode 0700, and API instruction writes follow the same temporary-file/rename process. JSON escaping overhead is allowed: encoded response files are bounded at 397,312 bytes. Both persistent files are git-ignored and remain until replaced or removed; no response history is retained.

Verification: API and server tests passed. Deployed checks confirmed authentication on both reads and PUT, unique IDs, complete instruction replacement/readback, pending/completed correlation, stale-reply isolation, oversized instruction preservation, acceptance of 65,536 response bytes, and an explicit error at 65,537 bytes. Tests also cover invalid UTF-8, escaped JSON size overhead, missing response fields, and persistence across router reconstruction. Live checks were paced within the existing rate limit; original file state was restored afterward. No lookup or Codex invocation ran.
