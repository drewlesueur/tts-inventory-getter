package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/drewlesueur/tts-inventory-getter/internal/sites"
	"github.com/drewlesueur/tts-inventory-getter/internal/store"
)

// blockedFetcher simulates a bot-protection wall (DataDome) on every fetch.
type blockedFetcher struct{}

func (blockedFetcher) Fetch(_ context.Context, _ string) (string, error) {
	return "", errors.New("[curl_cffi] blocked/error status=403 — datadome challenge still present after all bypass strategies")
}

func TestNorthshoreCacheFallbackUsesChattanoogaListing(t *testing.T) {
	const homepage = "https://www.northshoreag.com/"
	const chattanooga = homepage + "chattanooga-inventory.aspx"
	const nashville = homepage + "nashville-inventory.aspx"
	for _, tc := range []struct {
		name, source, cachedURL, stock, wantStock string
	}{
		{name: "reject sister lot", source: homepage, cachedURL: nashville, stock: "NASH-1"},
		{name: "reject legacy homepage snapshot", source: homepage, cachedURL: homepage, stock: "LEGACY-1"},
		{name: "accept Chattanooga snapshot", source: homepage, cachedURL: chattanooga, stock: "CHAT-1", wantStock: "CHAT-1"},
		{name: "keep explicit filters", source: chattanooga + "?_make=Ford", cachedURL: chattanooga, stock: "CHAT-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewMemoryResultStore()
			if err := st.UpsertCachedInventory(context.Background(), store.CachedInventory{
				SourceURL: tc.cachedURL,
				Items:     []model.InventoryItem{{StockID: tc.stock}},
			}); err != nil {
				t.Fatalf("seed cache: %v", err)
			}
			cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 5}
			svc := scrape.Service{Fetcher: alwaysErrFetcher{err: context.DeadlineExceeded}}
			server := NewServer(cfg, zap.NewNop(), svc, config.NewLoader("../../configs/sites"), st, testMetrics(), nil, nil, nil)
			forceLive := true
			body, err := json.Marshal(ScrapeRunRequest{URL: tc.source, Options: &ScrapeOptions{ForceLive: &forceLive}})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/scrape/run", bytes.NewReader(body))
			req.Header.Set("X-Service-Key", "k")
			w := httptest.NewRecorder()
			server.Router().ServeHTTP(w, req)
			var result struct {
				Source string
				Items  []model.InventoryItem
				Errors []model.StructuredError
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || len(result.Errors) == 0 || result.Errors[0].Code != "SCRAPE_RENDER_FAILED" {
				t.Fatalf("expected original scrape error, got HTTP %d: %v", w.Code, result.Errors)
			}
			if tc.wantStock == "" {
				if len(result.Items) != 0 || result.Source == "cache_fallback" {
					t.Fatalf("unexpected fallback %q: %+v", result.Source, result.Items)
				}
			} else if result.Source != "cache_fallback" || len(result.Items) != 1 || result.Items[0].StockID != tc.wantStock {
				t.Fatalf("expected Chattanooga cache, got %q: %+v", result.Source, result.Items)
			}
		})
	}
}

func TestJJSAdobeScrapeOnceEndpointsAlwaysUseSyncedCache(t *testing.T) {
	const sourceURL = "https://www.jjsadobeauto.com/cars-for-sale"
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 30}
	st := store.NewMemoryResultStore()
	if err := st.UpsertCachedInventory(context.Background(), store.CachedInventory{
		SourceURL: sourceURL,
		Items: []model.InventoryItem{
			{Title: "2021 Chevrolet Silverado 1500", StockID: "127974184"},
			{Title: "2023 Chevrolet Malibu RS", StockID: "127698256"},
		},
		// A stale synced cache must still be served; only local sync refreshes it.
		UpdatedAt: time.Now().UTC().Add(-48 * time.Hour),
	}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	server := NewServer(cfg, zap.NewNop(), scrape.Service{Fetcher: blockedFetcher{}}, config.NewLoader(t.TempDir()), st, testMetrics(), nil, nil, nil)
	router := server.Router()
	for _, path := range []string{"/v1/scrape/once", "/v1/scrape/once-and-result"} {
		body, _ := json.Marshal(map[string]any{
			"dealershipId": "jjs-adobe",
			"sourceUrl":    "https://jjsadobeauto.com/cars-for-sale/",
		})
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("X-Service-Key", "k")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected cached 200, got %d body=%s", path, w.Code, w.Body.String())
		}
		if !bytes.Contains(w.Body.Bytes(), []byte(`"progressStage":"completed_from_cache"`)) ||
			!bytes.Contains(w.Body.Bytes(), []byte(`"totalItems":2`)) {
			t.Fatalf("%s: expected two cached items, body=%s", path, w.Body.String())
		}
	}
}

func TestJJSAdobeScrapeOnceUsesFreshResultCacheBeforeSyncedCache(t *testing.T) {
	const sourceURL = "https://www.jjsadobeauto.com/cars-for-sale"
	const dealerID = "jjs-adobe"
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 30}
	st := store.NewMemoryResultStore()
	if err := st.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:       "existing-jjs-result",
		DealershipID:   dealerID,
		SourceURL:      sourceURL,
		Status:         model.RunStatusSuccess,
		StartedAt:      time.Now().UTC().Add(-time.Hour),
		FinishedAt:     time.Now().UTC().Add(-time.Hour),
		IdempotencyKey: scrapeOnceCacheKey(dealerID, sourceURL),
		Items:          []model.InventoryItem{{Title: "Cached JJS truck", StockID: "J1"}},
	}); err != nil {
		t.Fatalf("seed result cache: %v", err)
	}

	server := NewServer(cfg, zap.NewNop(), scrape.Service{Fetcher: blockedFetcher{}}, config.NewLoader(t.TempDir()), st, testMetrics(), nil, nil, nil)
	body, _ := json.Marshal(map[string]any{"dealershipId": dealerID, "sourceUrl": sourceURL})
	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(body))
	req.Header.Set("X-Service-Key", "k")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.Router().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("existing-jjs-result")) {
		t.Fatalf("expected existing 24-hour result cache, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHybridScrapeRunFallsBackToCacheAndFlags(t *testing.T) {
	const sourceURL = "https://www.blocked-dealer.test/cars-for-sale"
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 30}
	loader := config.NewLoader(t.TempDir())
	key := sites.CacheKeyForSourceURL(sourceURL)
	if err := loader.SaveByName(key, config.SiteConfig{
		Name: key, BaseURL: sourceURL,
		ListPage: config.ListPageConfig{CardSelector: ".vehicle-card"},
	}); err != nil {
		t.Fatalf("seed site config: %v", err)
	}

	st := store.NewMemoryResultStore()
	staleAt := time.Now().UTC().Add(-24 * time.Hour)
	if err := st.UpsertCachedInventory(context.Background(), store.CachedInventory{
		SourceURL: sourceURL,
		Items: []model.InventoryItem{
			{Title: "2020 Audi A4", StockID: "S1", VIN: "WAUENAF40LN000001"},
			{Title: "2021 BMW 330i", StockID: "S2", VIN: "3MW5R1J00M8000002"},
		},
		UpdatedAt: staleAt,
	}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	svc := scrape.Service{Fetcher: blockedFetcher{}, Extractors: []scrape.Extractor{scrape.DOMExtractor{}}, Concurrency: 1}
	server := NewServer(cfg, zap.NewNop(), svc, loader, st, testMetrics(), nil, nil, nil)
	r := server.Router()

	runScrape := func() map[string]any {
		body, _ := json.Marshal(map[string]any{"url": sourceURL, "timeoutSec": 10})
		req := httptest.NewRequest(http.MethodPost, "/v1/scrape/run", bytes.NewReader(body))
		req.Header.Set("X-Service-Key", "k")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("bad response json: %v", err)
		}
		return resp
	}

	// 1st call: live scrape fails bot-blocked -> served from cache, URL flagged.
	resp := runScrape()
	if resp["source"] != "cache_fallback" {
		t.Fatalf("expected cache_fallback source, got %v (resp=%v)", resp["source"], resp)
	}
	if int(resp["itemCount"].(float64)) != 2 {
		t.Fatalf("expected 2 cached items got %v", resp["itemCount"])
	}
	if flagged, _ := st.IsProtectedURL(context.Background(), sourceURL); !flagged {
		t.Fatalf("expected url flagged as protected after bot-blocked scrape")
	}

	// 2nd call: flagged -> cache served directly without a live attempt.
	resp = runScrape()
	if resp["source"] != "cache" {
		t.Fatalf("expected cache source on flagged url, got %v", resp["source"])
	}

	// Pending-sync lists the flagged url because its cache is 24h old.
	req := httptest.NewRequest(http.MethodGet, "/v1/scrape/pending-sync?maxAgeHours=12", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("pending-sync expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var pendingResp struct {
		Pending []struct {
			URL      string `json:"url"`
			HasCache bool   `json:"hasCache"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pendingResp); err != nil {
		t.Fatalf("bad pending json: %v", err)
	}
	if len(pendingResp.Pending) != 1 || pendingResp.Pending[0].URL != sourceURL || !pendingResp.Pending[0].HasCache {
		t.Fatalf("expected 1 pending entry for %s with cache, got %+v", sourceURL, pendingResp.Pending)
	}

	// Simulate an unflagged cloud URL. A cache-only hybrid sync must flag it
	// again so /v1/scrape/run routes directly to the fresh cache.
	if err := st.UnflagProtectedURL(context.Background(), sourceURL); err != nil {
		t.Fatalf("unflag protected url: %v", err)
	}

	// Fresh sync via /v1/scrape/sync flags it and clears it from pending.
	syncBody, _ := json.Marshal(map[string]any{
		"url":        sourceURL,
		"skipUpsert": true,
		"items": []map[string]any{
			{"title": "2020 Audi A4", "stockId": "S1"},
			{"title": "2021 BMW 330i", "stockId": "S2"},
			{"title": "2019 Honda Civic", "stockId": "S3"},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/scrape/sync", bytes.NewReader(syncBody))
	req.Header.Set("X-Service-Key", "k")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("sync expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var syncResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("bad sync response json: %v", err)
	}
	if syncResp["accountId"] != "" || syncResp["dealershipId"] != "" || syncResp["upserted"] != false {
		t.Fatalf("cache-only sync must remain URL-scoped, got %+v", syncResp)
	}
	if flagged, _ := st.IsProtectedURL(context.Background(), sourceURL); !flagged {
		t.Fatal("cache-only sync must flag URL for cache-first scrape routing")
	}

	// The asynchronous scrape path used by /scrapeInventoryPage must use the
	// same protected-domain cache routing as /v1/scrape/run.
	onceBody, _ := json.Marshal(map[string]any{
		"dealershipId": "any-dealer",
		"sourceUrl":    sourceURL,
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(onceBody))
	req.Header.Set("X-Service-Key", "k")
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("protected scrape-once must return cache immediately, got %d body=%s", w.Code, w.Body.String())
	}
	var onceResp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &onceResp); err != nil {
		t.Fatalf("bad scrape-once cache response: %v", err)
	}
	if onceResp["status"] != "ok" || onceResp["resultStatus"] != "success" || int(onceResp["totalItems"].(float64)) != 3 {
		t.Fatalf("expected completed 3-item scrape-once cache response, got %+v", onceResp)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/scrape/pending-sync?maxAgeHours=12", nil)
	req.Header.Set("X-Service-Key", "k")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	pendingResp.Pending = nil
	_ = json.Unmarshal(w.Body.Bytes(), &pendingResp)
	if len(pendingResp.Pending) != 0 {
		t.Fatalf("expected no pending after fresh sync, got %+v", pendingResp.Pending)
	}

	// And the flagged url now serves the fresh 3-item cache.
	resp = runScrape()
	if resp["source"] != "cache" || int(resp["itemCount"].(float64)) != 3 {
		t.Fatalf("expected 3-item cache serve after sync, got source=%v count=%v", resp["source"], resp["itemCount"])
	}
}

// The cache is URL-driven, not account-driven: a URL variant (non-www, http,
// different inventory path) registered by another account must hit the same
// domain-wide cache instead of live-scraping a bot-protected host.
func TestHybridCacheServesURLVariantsOnSameHost(t *testing.T) {
	const cachedURL = "https://www.blocked-dealer.test/cars-for-sale"
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 30}
	loader := config.NewLoader(t.TempDir())

	st := store.NewMemoryResultStore()
	if err := st.UpsertCachedInventory(context.Background(), store.CachedInventory{
		SourceURL: cachedURL,
		Items: []model.InventoryItem{
			{Title: "2020 Audi A4", StockID: "S1", VIN: "WAUENAF40LN000001"},
			{Title: "2021 BMW 330i", StockID: "S2", VIN: "3MW5R1J00M8000002"},
		},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	if err := st.FlagProtectedURL(context.Background(), store.ProtectedURL{SourceURL: cachedURL, Reason: "datadome"}); err != nil {
		t.Fatalf("flag protected: %v", err)
	}

	svc := scrape.Service{Fetcher: blockedFetcher{}, Extractors: []scrape.Extractor{scrape.DOMExtractor{}}, Concurrency: 1}
	server := NewServer(cfg, zap.NewNop(), svc, loader, st, testMetrics(), nil, nil, nil)
	r := server.Router()

	variants := []string{
		"https://blocked-dealer.test/cars-for-sale",      // no www
		"http://www.blocked-dealer.test/cars-for-sale",   // http
		"https://www.blocked-dealer.test/cars-for-sale/", // trailing slash
		"https://blocked-dealer.test/inventory",          // different path
	}
	for _, variant := range variants {
		body, _ := json.Marshal(map[string]any{"url": variant, "timeoutSec": 10})
		req := httptest.NewRequest(http.MethodPost, "/v1/scrape/run", bytes.NewReader(body))
		req.Header.Set("X-Service-Key", "k")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200 got %d body=%s", variant, w.Code, w.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: bad response json: %v", variant, err)
		}
		if resp["source"] != "cache" {
			t.Fatalf("%s: expected cache source, got %v (resp=%v)", variant, resp["source"], resp)
		}
		if int(resp["itemCount"].(float64)) != 2 {
			t.Fatalf("%s: expected 2 cached items got %v", variant, resp["itemCount"])
		}
	}
}

// A cache-only URL whose idempotency key is still held by an older, non-fresh
// result row must not blow up: idempotency_key is uniquely indexed while
// UpsertResult conflict-resolves on result_id, so serving from cache with a new
// result id used to fail with "UNIQUE constraint failed" (HTTP 500). TapToSign
// surfaced that as a 502 on /scrapeInventoryPage.
func TestScrapeOnceFromCacheReplacesStaleIdempotencyRow(t *testing.T) {
	const sourceURL = "https://www.jjsadobeauto.com/cars-for-sale"
	const dealerID = "test_dea_test_11223"
	ctx := context.Background()

	st, err := store.NewSQLiteResultStore(filepath.Join(t.TempDir(), "results.db"))
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}

	// An earlier live scrape failed and left the cache key on its row.
	if err := st.UpsertResult(ctx, model.ScrapeResult{
		ResultID:       "stale-failed-result",
		DealershipID:   dealerID,
		SourceURL:      sourceURL,
		Status:         model.RunStatusPartial,
		StartedAt:      time.Now().UTC().Add(-2 * time.Hour),
		FinishedAt:     time.Now().UTC().Add(-2 * time.Hour),
		IdempotencyKey: scrapeOnceCacheKey(dealerID, sourceURL),
		ProgressStage:  "completed_with_errors",
	}); err != nil {
		t.Fatalf("seed stale result: %v", err)
	}
	if err := st.UpsertCachedInventory(ctx, store.CachedInventory{
		SourceURL: sourceURL,
		Items: []model.InventoryItem{
			{Title: "2017 Buick Encore Preferred", StockID: "124310070"},
			{Title: "2021 Chevrolet Silverado 1500", StockID: "127974184"},
		},
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}

	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 30}
	router := NewServer(cfg, zap.NewNop(), scrape.Service{Fetcher: blockedFetcher{}}, config.NewLoader(t.TempDir()), st, testMetrics(), nil, nil, nil).Router()

	// Repeat the call: every request mints a new result id against the same key.
	for attempt := 1; attempt <= 2; attempt++ {
		body, _ := json.Marshal(map[string]any{"dealershipId": dealerID, "sourceUrl": sourceURL})
		req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(body))
		req.Header.Set("X-Service-Key", "k")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("attempt %d: expected 200, got %d body=%s", attempt, w.Code, w.Body.String())
		}
		if !bytes.Contains(w.Body.Bytes(), []byte(`"progressStage":"completed_from_cache"`)) ||
			!bytes.Contains(w.Body.Bytes(), []byte(`"totalItems":2`)) {
			t.Fatalf("attempt %d: expected 2 cached items, body=%s", attempt, w.Body.String())
		}
	}
}

func TestStockedInventoryRequiresFreshManualPull(t *testing.T) {
	const source = "https://stock-fixture.invalid/new-vehicles/"
	const dealer = "stock-fixture"
	cfg := config.Config{ServiceKey: "fixture-key", RequestBodyLimitMB: 2, RateLimitRPS: 30, RateLimitBurst: 30}
	loader := config.NewLoader(t.TempDir())
	key := sites.CacheKeyForSourceURL(source)
	if err := loader.SaveByName(key, config.SiteConfig{Name: key, BaseURL: source,
		CarsCommerce: &config.CarsCommerceConfig{SkipUnstockedInTransit: true},
	}); err != nil {
		t.Fatal(err)
	}
	st := store.NewMemoryResultStore()
	ctx := context.Background()
	if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL: source}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCachedInventory(ctx, store.CachedInventory{SourceURL: source,
		Items: []model.InventoryItem{{StockID: "stale-stock"}}, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", nil)
	s := NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, st, testMetrics(), nil, nil, nil)
	if s.serveCacheOnlyScrapeOnce(httptest.NewRecorder(), req, dealer, source, "fixture") {
		t.Fatal("old protection flag intercepted the configured provider pull")
	}
	run := httptest.NewRequest(http.MethodPost, "/v1/scrape/run", bytes.NewBufferString(`{"url":"`+source+`"}`))
	run.Header.Set("X-Service-Key", "fixture-key")
	run.Header.Set("Content-Type", "application/json")
	empty := httptest.NewRecorder()
	s.Router().ServeHTTP(empty, run)
	// The incomplete fixture config fails before any provider request. Old cache
	// entries must still stay out of the result for this live-only source.
	if empty.Code != http.StatusOK || !bytes.Contains(empty.Body.Bytes(), []byte("CARS_COMMERCE_FETCH_FAILED")) ||
		bytes.Contains(empty.Body.Bytes(), []byte("stale-stock")) {
		t.Fatalf("failed live pull returned %d: %s", empty.Code, empty.Body.String())
	}
	cfg.CacheOnlyURLs = []string{source}
	s = NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, st, testMetrics(), nil, nil, nil)
	w := httptest.NewRecorder()
	if !s.serveCacheOnlyScrapeOnce(w, req, dealer, source, "fixture") ||
		w.Code != http.StatusConflict || !bytes.Contains(w.Body.Bytes(), []byte("LIVE_INVENTORY_REQUIRED")) ||
		bytes.Contains(w.Body.Bytes(), []byte("stale-stock")) {
		t.Fatalf("explicit cache-only configuration returned %d: %s", w.Code, w.Body.String())
	}
}

type stockPullTransport func(*http.Request) (*http.Response, error)

func (f stockPullTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestOverlappingFreshStockPullsKeepBothResults(t *testing.T) {
	const source = "https://stock-fixture.invalid/new-vehicles/"
	const dealer = "stock-fixture"
	cfg := config.Config{ServiceKey: "fixture-key", RequestBodyLimitMB: 2, RateLimitRPS: 30, RateLimitBurst: 30, DefaultRunTimeoutSec: 5}
	loader := config.NewLoader(t.TempDir())
	key := sites.CacheKeyForSourceURL(source)
	if err := loader.SaveByName(key, config.SiteConfig{Name: key, BaseURL: source,
		CarsCommerce: &config.CarsCommerceConfig{CCID: "1234", SearchKey: "fixture", VehicleType: "New", SkipUnstockedInTransit: true},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := store.NewSQLiteResultStore(filepath.Join(t.TempDir(), "overlap.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	http.DefaultTransport = stockPullTransport(func(req *http.Request) (*http.Response, error) {
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		body := `{"data":{"listings":[{"vin":"4S4GUHD68T3726848","stock":"6N5625","type":"New","vdp_url":"/inventory/new-test"}]},"meta":{"pagination":{"current_page":1,"total_pages":1,"total":1,"count":1}}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	s := NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, st, testMetrics(), nil, nil, nil)
	router := s.Router()
	startPull := func() string {
		req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once",
			bytes.NewBufferString(`{"dealershipId":"`+dealer+`","sourceUrl":"`+source+`"}`))
		req.Header.Set("X-Service-Key", "fixture-key")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var response struct{ ResultID string }
		if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.ResultID == "" {
			t.Fatalf("scrape start returned %d: %s", w.Code, w.Body.String())
		}
		return response.ResultID
	}
	first, second := startPull(), startPull()
	if first == second {
		t.Fatal("independent pulls shared a result ID")
	}
	unblock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for _, id := range []string{first, second} {
		for {
			result, err := st.GetResult(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status == model.RunStatusSuccess && len(result.Items) == 1 && result.IdempotencyKey == "" {
				break
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatalf("pull %s failed to publish its result, last status %q", id, result.Status)
			}
		}
	}
}

func TestTwoPagePreviewRequiresExactCache(t *testing.T) {
	const first, second = "https://fixture.invalid/new", "https://fixture.invalid/used"
	st := store.NewMemoryResultStore()
	ctx := context.Background()
	if err := st.UpsertCachedInventory(ctx, store.CachedInventory{SourceURL:first, Items:[]model.InventoryItem{{StockID:"FIRST"}}, UpdatedAt:time.Now()}); err != nil { t.Fatal(err) }
	if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL:first}); err != nil { t.Fatal(err) }
	s := NewServer(config.Config{ServiceKey:"k"}, zap.NewNop(), scrape.Service{}, config.NewLoader(t.TempDir()), st, testMetrics(), nil, nil, nil)
	for _, tc := range []struct{url string; exact bool; status int}{
		{second,false,200}, {second,true,404}, {first,true,200},
	} {
		body,_ := json.Marshal(ScrapeOnceRequest{DealershipID:"dealer",SourceURL:tc.url,SiteConfig:&config.SiteConfig{}})
		r := httptest.NewRequest("POST","/v1/scrape/once",bytes.NewReader(body))
		if tc.exact { r.Header.Set("X-TTS-Exact-Inventory-Page","1") }
		w := httptest.NewRecorder()
		s.handleScrapeOnce(w,r)
		if w.Code != tc.status || (tc.status == 200) != strings.Contains(w.Body.String(),"FIRST") { t.Fatalf("%+v: %d %s",tc,w.Code,w.Body) }
	}
}

type autoSenseFetcher struct{}

func (autoSenseFetcher) Fetch(_ context.Context, _ string) (string, error) {
	return `<div data-cy="vehicle-card">
		<a href="/inventory/used-2017-audi-q7"><h2>2017 Audi Q7</h2></a>
		<span class="srp-stocknum">Stock # <!-- -->N1587</span>
		<span class="label-price">$13,250</span>
		<img class="img-srp" src="https://static.overfuel.com/photos/test.webp">
	</div>`, nil
}

func TestAutoSenseProtectedCacheMiss(t *testing.T) {
	const old = "https://www.autosensenh.com/search/used-chichester-nh/"
	const current = "https://www.autosensenh.com/used-cars-in-chichester-nh"
	for _, source := range []string{current, old} {
		t.Run(source, func(t *testing.T) {
			st := store.NewMemoryResultStore()
			if err := st.FlagProtectedURL(context.Background(), store.ProtectedURL{SourceURL: old}); err != nil {
				t.Fatal(err)
			}
			loader := config.NewLoader(filepath.Join("..", "..", "configs", "sites"))
			svc := scrape.Service{Fetcher: autoSenseFetcher{}, Extractors: []scrape.Extractor{scrape.DOMExtractor{}}, Concurrency: 1, Logger: zap.NewNop()}
			server := NewServer(config.Config{DefaultRunTimeoutSec: 10}, zap.NewNop(), svc, loader, st, testMetrics(), nil, nil, nil)
			body, _ := json.Marshal(ScrapeOnceRequest{DealershipID: "dealer", SourceURL: source})
			request := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/v1/scrape/once-and-result", bytes.NewReader(body))
				r.Header.Set("X-TTS-Exact-Inventory-Page", "1")
				w := httptest.NewRecorder()
				server.handleScrapeOnceAndResult(w, r)
				return w
			}
			server.cfg.CacheOnlyURLs = []string{source}
			if w := request(); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "CACHE_NOT_FOUND") {
				t.Fatalf("static cache-only: %d %s", w.Code, w.Body)
			}
			server.cfg.CacheOnlyURLs = nil
			if w := request(); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "N1587") {
				t.Fatalf("dynamic cache miss: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestServerListingCacheScope(t *testing.T) {
	for _, source := range []string{"https://cardomemi.com/inventory", "https://garagemahalmotors.com/inventory"} {
		st := store.NewMemoryResultStore()
		if err := st.FlagProtectedURL(t.Context(), store.ProtectedURL{SourceURL: source}); err != nil {
			t.Fatal(err)
		}
		server := NewServer(config.Config{}, zap.NewNop(), scrape.Service{}, config.NewLoader(t.TempDir()), st, testMetrics(), nil, nil, nil)
		if err := st.UpsertCachedInventory(t.Context(), store.CachedInventory{
			SourceURL: source+"?page=2", UpdatedAt: time.Now(), Items: []model.InventoryItem{{StockID: "partial"}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := server.cachedInventoryFor(t.Context(), source); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("a single page must never substitute for the complete URL")
		}
		if server.shouldServeFromCache(t.Context(), source) {
			t.Fatalf("stale protected flag masks adapter for %s", source)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", nil)
		input := ScrapeOnceRequest{DealershipID: "dealer", SourceURL: source}
		fullKey := scrapeOnceRequestKey(req, input)
		if fullKey == scrapeOnceCacheKey(input.DealershipID, source) {
			t.Fatal("legacy first-page cache can mask complete result")
		}
		input.Options = &ScrapeOptions{MaxItems: 1}
		if fullKey == scrapeOnceRequestKey(req, input) {
			t.Fatal("limited preview shares full cache")
		}
		if scrape.ServerListingHost(source+"?page=2") != "" {
			t.Fatal("explicit page intercepted by full inventory adapter")
		}
	}
}

func TestCompleteListingsIgnoreLegacyCaches(t *testing.T) {
	ctx := context.Background()
	for _, source := range []string{"https://crsamerica.com/inventory", "https://redrocknissan.com/cars/new-vehicles", "https://cardomemi.com/inventory"} {
		t.Run(source, func(t *testing.T) {
			const dealer = "fixture"
			loader := config.NewLoader(t.TempDir())
			key := sites.CacheKeyForSourceURL(source)
			loader.Cache(key, config.SiteConfig{Name: key, BaseURL: source, ListPage: config.ListPageConfig{CardSelector: "li"}})
			st := store.NewMemoryResultStore()
			stale := []model.InventoryItem{{StockID: "stale-stock", VIN: "1HGCM82633A000007"}}
			if err := st.UpsertResult(ctx, model.ScrapeResult{
				ResultID: "old", DealershipID: dealer, SourceURL: source, Items: stale,
				Status: model.RunStatusSuccess, FinishedAt: time.Now(), IdempotencyKey: scrapeOnceCacheKey(dealer, source),
			}); err != nil {
				t.Fatal(err)
			}
			if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL: source}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertCachedInventory(ctx, store.CachedInventory{
				SourceURL: source, Items: stale, UpdatedAt: time.Now().Add(-72*time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{ServiceKey: "fixture", ScrapeMaxAttempts: 1, DefaultRunTimeoutSec: 10,
				RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20}
			server := NewServer(cfg, zap.NewNop(), scrape.Service{Fetcher: blockedFetcher{}}, loader, st, testMetrics(), nil, nil, nil)
			req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once-and-result",
				strings.NewReader(`{"dealershipId":"fixture","sourceUrl":"`+source+`"}`))
			req.Header.Set("X-Service-Key", cfg.ServiceKey)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			server.Router().ServeHTTP(w, req)
			var reply struct { Result model.ScrapeResult }
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil ||
				reply.Result.Status != model.RunStatusFailed || len(reply.Result.Items) != 0 ||
				!strings.Contains(reply.Result.FailureReason, "blocked") {
				t.Fatalf("expected a live failure without cache fallback, got %d: %.300s", w.Code, w.Body.String())
			}
		})
	}
}

func TestCompleteInventoryRejectsUnverifiedCache(t *testing.T) {
	ctx := context.Background()
	loader := config.NewLoader("../../configs/sites")
	cfg := config.Config{ServiceKey: "fixture-key", RequestBodyLimitMB: 2, RateLimitRPS: 30, RateLimitBurst: 30, DefaultRunTimeoutSec: 10}
	for _, source := range []string{
		"https://www.jnautosales.com/used-vehicles-huntington-ut",
		"https://www.seacoastmazda.com/searchnew.aspx",
	} {
		t.Run(source, func(t *testing.T) {
			site, err := loader.LoadByName(sites.CacheKeyForSourceURL(source))
			if err != nil { t.Fatal(err) }
			items := []model.InventoryItem{{StockID: "stale-stock", VIN: "JM1BPAAL4V1918063"}}
			now := time.Now()
			if isFreshScrapeCacheForSite(model.ScrapeResult{Status: model.RunStatusSuccess, Items: items, FinishedAt: now}, site, now) {
				t.Fatal("a cached row does not establish listing completeness")
			}
			st := store.NewMemoryResultStore()
			if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL: source}); err != nil { t.Fatal(err) }
			if err := st.UpsertCachedInventory(ctx, store.CachedInventory{SourceURL: source, Items: items, UpdatedAt: now}); err != nil { t.Fatal(err) }
			server := NewServer(cfg, zap.NewNop(), scrape.Service{Fetcher: blockedFetcher{}}, loader, st, testMetrics(), nil, nil, nil)
			req := httptest.NewRequest(http.MethodPost, "/v1/scrape/run", strings.NewReader(`{"url":"`+source+`"}`))
			req.Header.Set("X-Service-Key", cfg.ServiceKey)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			server.Router().ServeHTTP(w, req)
			var result struct {
				Items []model.InventoryItem
				Errors []model.StructuredError
			}
			if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != 0 || len(result.Errors) == 0 ||
				!strings.Contains(result.Errors[0].Message, "403") {
				t.Fatalf("expected the access failure without cached vehicles, got %s", w.Body.String())
			}
		})
	}
}
