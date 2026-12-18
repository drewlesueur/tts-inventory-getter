package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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

type fixtureFetcher struct {
	list string
	d1   string
	d2   string
}

func TestSiteConfigCacheDeleteBySourceURL(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	dir := t.TempDir()
	loader := config.NewLoader(dir)
	key := sites.CacheKeyForSourceURL("https://www.idealcarsaz.com/used-cars-in-mesa-az/")
	if err := loader.SaveByName(key, config.SiteConfig{
		Name:    key,
		BaseURL: "https://www.idealcarsaz.com/used-cars-in-mesa-az/",
		ListPage: config.ListPageConfig{
			CardSelector: ".vehicle-card",
		},
	}); err != nil {
		t.Fatalf("seed cache save failed: %v", err)
	}

	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodDelete, "/v1/site-config-cache?sourceUrl=https://www.idealcarsaz.com/used-cars-in-mesa-az/", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}

	cachePath := filepath.Join(dir, "urlkey_dXJsOjp3d3cuaWRlYWxjYXJzYXouY29tL3VzZWQtY2Fycy1pbi1tZXNhLWF6.yaml")
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("expected cache file deleted, stat err=%v", err)
	}
}

func TestSiteConfigCacheClearAll(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	dir := t.TempDir()
	loader := config.NewLoader(dir)
	_ = loader.SaveByName("url::a.test/inventory", config.SiteConfig{Name: "url::a.test/inventory", BaseURL: "https://a.test/inventory", ListPage: config.ListPageConfig{CardSelector: ".vehicle-card"}})
	_ = loader.SaveByName("url::b.test/inventory", config.SiteConfig{Name: "url::b.test/inventory", BaseURL: "https://b.test/inventory", ListPage: config.ListPageConfig{CardSelector: ".vehicle-card"}})

	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodDelete, "/v1/site-config-cache?all=true", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}

	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir failed: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("expected no cache files after clear-all, got %d", len(files))
	}
}

func (f fixtureFetcher) Fetch(_ context.Context, url string) (string, error) {
	switch {
	case url == "https://dealer.test/inventory":
		return f.list, nil
	case url == "https://dealer.test/inventory/car-1":
		return f.d1, nil
	case url == "https://dealer.test/inventory/car-2":
		return f.d2, nil
	default:
		return "", nil
	}
}

func TestScrapeOnceEndpoint(t *testing.T) {
	list, _ := os.ReadFile("../../test/fixtures/inventory_list.html")
	d1, _ := os.ReadFile("../../test/fixtures/detail_car_1.html")
	d2, _ := os.ReadFile("../../test/fixtures/detail_car_2.html")

	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	site := config.SiteConfig{}
	site.ListPage.CardSelector = ".vehicle-card"
	site.ListPage.TitleSelector = "h2"
	site.ListPage.URLSelector = "a"
	site.ListPage.StockSelector = ".stock"
	site.ListPage.PriceSelector = ".price"
	site.ListPage.ImageSelector = "img"
	site.DetailPage.ImageSelectors = []string{".gallery img"}

	svc := scrape.Service{Fetcher: fixtureFetcher{list: string(list), d1: string(d1), d2: string(d2)}, DetailFetcher: scrape.HTMLDetailFetcher{Fetcher: fixtureFetcher{list: string(list), d1: string(d1), d2: string(d2)}}, Extractors: []scrape.Extractor{scrape.LoopHTMLExtractor{}, scrape.DOMExtractor{}}, Concurrency: 2}
	server := NewServer(cfg, zap.NewNop(), svc, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	r := server.Router()

	payload := map[string]any{"dealershipId": "x", "sourceUrl": "https://dealer.test/inventory", "siteConfig": site}
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 got %d body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("resultId")) {
		t.Fatalf("expected resultId in response: %s", w.Body.String())
	}
}

func TestScrapeOnceEndpoint_IdempotencyDoesNotReuseAcrossDifferentSourceURL(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	site := config.SiteConfig{}
	svc := scrape.Service{}
	server := NewServer(cfg, zap.NewNop(), svc, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:       "existing-result",
		DealershipID:   "test_del_test_12333",
		SourceURL:      "https://www.idealcarsaz.com/used-cars-in-mesa-az",
		Status:         model.RunStatusSuccess,
		StartedAt:      time.Now().UTC(),
		IdempotencyKey: "run-2026-05-11",
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}

	payload := map[string]any{
		"dealershipId":   "test_del_test_12333",
		"sourceUrl":      "https://www.txtcharlie.com/inventory/",
		"siteConfig":     site,
		"idempotencyKey": "run-2026-05-11",
	}
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for different sourceUrl with same idempotency key, got %d body=%s", w.Code, w.Body.String())
	}
	if bytes.Contains(w.Body.Bytes(), []byte("existing-result")) {
		t.Fatalf("expected not to reuse previous result for different sourceUrl: %s", w.Body.String())
	}
}

func TestScrapeOnceEndpoint_ReturnsSuccessfulCacheFor24Hours(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 1, ScrapeMaxAttempts: 1}
	mem := store.NewMemoryResultStore()
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	router := server.Router()
	cacheKey := scrapeOnceCacheKey("fresh-dealer", "https://dealer.test/inventory/")
	if err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:       "cached-result",
		DealershipID:   "fresh-dealer",
		SourceURL:      "https://dealer.test/inventory/",
		Status:         model.RunStatusSuccess,
		StartedAt:      time.Now().UTC().Add(-time.Hour),
		FinishedAt:     time.Now().UTC().Add(-time.Hour),
		IdempotencyKey: cacheKey,
		Items:          []model.InventoryItem{{StockID: "A1", Title: "Cached truck"}},
	}); err != nil {
		t.Fatalf("seed cache: %v", err)
	}
	payload := map[string]any{
		"dealershipId":   "fresh-dealer",
		"sourceUrl":      "https://dealer.test/inventory/",
		"idempotencyKey": "any-client-key",
		"siteConfig": map[string]any{
			"name":     "fresh-dealer",
			"listPage": map[string]any{"cardSelector": ".vehicle-card"},
		},
	}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/once", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("cached-result")) {
		t.Fatalf("expected cached 200 response, got %d body=%s", w.Code, w.Body.String())
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/v1/results", nil)
	deleteReq.Header.Set("X-Service-Key", "k")
	deleteResp := httptest.NewRecorder()
	router.ServeHTTP(deleteResp, deleteReq)
	if deleteResp.Code != http.StatusOK {
		t.Fatalf("expected cache delete 200, got %d body=%s", deleteResp.Code, deleteResp.Body.String())
	}
	if _, err := mem.FindByIdempotency(context.Background(), cacheKey); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected scrape cache mapping to be deleted, got %v", err)
	}
}

func TestGetResultEndpointIncludesScrapedInventoryCount(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:      "result-1",
		DealershipID:  "dealer-1",
		SourceURL:     "https://dealer.test/inventory",
		Status:        model.RunStatusSuccess,
		StartedAt:     time.Now().UTC(),
		FinishedAt:    time.Now().UTC(),
		TotalItems:    2,
		SuccessItems:  2,
		ProgressStage: "completed",
		Items: []model.InventoryItem{
			{StockID: "A1", Title: "Car A"},
			{StockID: "B2", Title: "Car B"},
		},
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodGet, "/v1/results/result-1", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ResultID              string `json:"resultId"`
		ResultStatus          string `json:"resultStatus"`
		ProgressStage         string `json:"progressStage"`
		ScrapedInventoryCount int    `json:"scrapedInventoryCount"`
		TotalItems            int    `json:"totalItems"`
		Result                struct {
			TotalItems int `json:"totalItems"`
		} `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if resp.ResultID != "result-1" || resp.ResultStatus != string(model.RunStatusSuccess) {
		t.Fatalf("unexpected response identity/status: %#v", resp)
	}
	if resp.ProgressStage != "completed" {
		t.Fatalf("expected progressStage=completed, got %#v", resp)
	}
	if resp.ScrapedInventoryCount != 2 || resp.TotalItems != 2 || resp.Result.TotalItems != 2 {
		t.Fatalf("expected scraped inventory count 2, got %#v", resp)
	}
}

func TestGetResultEndpointCountsUniqueVINs(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:      "result-vins",
		DealershipID:  "dealer-1",
		SourceURL:     "https://dealer.test/inventory",
		Status:        model.RunStatusSuccess,
		StartedAt:     time.Now().UTC(),
		FinishedAt:    time.Now().UTC(),
		TotalItems:    3,
		SuccessItems:  3,
		ProgressStage: "completed",
		Items: []model.InventoryItem{
			{StockID: "A1", VIN: "5FRYD4H95GB010521", Title: "Car A"},
			{StockID: "A2", VIN: "5fryd4h95gb010521", Title: "Car A duplicate"},
			{StockID: "B1", VIN: "1HGCM82633A123456", Title: "Car B"},
		},
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodGet, "/v1/results/result-vins", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ScrapedInventoryCount int `json:"scrapedInventoryCount"`
		TotalItems            int `json:"totalItems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if resp.ScrapedInventoryCount != 2 || resp.TotalItems != 2 {
		t.Fatalf("expected unique VIN count 2, got %#v", resp)
	}
}

func TestGetResultEndpointHidesUnstableDiscoveryCountWhileRunning(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:      "running-result",
		DealershipID:  "dealer-1",
		SourceURL:     "https://dealer.test/inventory",
		Status:        model.RunStatusRunning,
		StartedAt:     time.Now().UTC(),
		TotalItems:    34,
		SuccessItems:  34,
		AttemptCount:  1,
		ProgressStage: "pages_collected",
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodGet, "/v1/results/running-result", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ResultStatus          string `json:"resultStatus"`
		ProgressStage         string `json:"progressStage"`
		ScrapedInventoryCount int    `json:"scrapedInventoryCount"`
		TotalItems            int    `json:"totalItems"`
		Progress              any    `json:"progress"`
		Result                any    `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if resp.ResultStatus != string(model.RunStatusRunning) || resp.ProgressStage != "pages_collected" {
		t.Fatalf("unexpected running status/stage: %#v", resp)
	}
	if resp.ScrapedInventoryCount != 0 || resp.TotalItems != 0 {
		t.Fatalf("expected unstable discovery count to be hidden, got %#v", resp)
	}
	if resp.Progress != nil || resp.Result != nil {
		t.Fatalf("expected minimal running response without progress/result objects, got %#v", resp)
	}
}

func TestGetResultEndpointReturnsStableDedupedCountWhileRunning(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:      "running-deduped-result",
		DealershipID:  "dealer-1",
		SourceURL:     "https://dealer.test/inventory",
		Status:        model.RunStatusRunning,
		StartedAt:     time.Now().UTC(),
		TotalItems:    27,
		SuccessItems:  27,
		AttemptCount:  1,
		ProgressStage: "items_deduped",
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodGet, "/v1/results/running-deduped-result", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ResultStatus          string `json:"resultStatus"`
		ProgressStage         string `json:"progressStage"`
		ScrapedInventoryCount int    `json:"scrapedInventoryCount"`
		TotalItems            int    `json:"totalItems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if resp.ResultStatus != string(model.RunStatusRunning) || resp.ProgressStage != "items_deduped" {
		t.Fatalf("unexpected running status/stage: %#v", resp)
	}
	if resp.ScrapedInventoryCount != 27 || resp.TotalItems != 27 {
		t.Fatalf("expected stable deduped count 27, got %#v", resp)
	}
}

func TestGetResultEndpointHidesDetailsProgressCountWhileRunning(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	mem := store.NewMemoryResultStore()
	err := mem.UpsertResult(context.Background(), model.ScrapeResult{
		ResultID:      "running-details-result",
		DealershipID:  "dealer-1",
		SourceURL:     "https://dealer.test/inventory",
		Status:        model.RunStatusRunning,
		StartedAt:     time.Now().UTC(),
		TotalItems:    78,
		SuccessItems:  78,
		AttemptCount:  1,
		ProgressStage: "details_progress",
	})
	if err != nil {
		t.Fatalf("seed upsert failed: %v", err)
	}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, mem, testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodGet, "/v1/results/running-details-result", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		ResultStatus          string `json:"resultStatus"`
		ProgressStage         string `json:"progressStage"`
		ScrapedInventoryCount int    `json:"scrapedInventoryCount"`
		TotalItems            int    `json:"totalItems"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if resp.ResultStatus != string(model.RunStatusRunning) || resp.ProgressStage != "details_progress" {
		t.Fatalf("unexpected running status/stage: %#v", resp)
	}
	if resp.ScrapedInventoryCount != 0 || resp.TotalItems != 0 {
		t.Fatalf("expected details progress count to be hidden, got %#v", resp)
	}
}

func TestDailyUpsertCronEndpointTriggersConfiguredJob(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	called := make(chan struct{}, 1)
	server.SetDailyUpsertJob(func() {
		called <- struct{}{}
	})
	r := server.Router()

	req := httptest.NewRequest(http.MethodPost, "/v1/cron/daily-upsert", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 got %d body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("daily-upsert")) {
		t.Fatalf("expected job name in response: %s", w.Body.String())
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("expected daily upsert job to be called")
	}
}

func TestManualLoadDailyUpsertEndpointTriggersConfiguredJob(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	called := make(chan struct{}, 1)
	server.SetDailyUpsertJob(func() {
		called <- struct{}{}
	})
	r := server.Router()

	req := httptest.NewRequest(http.MethodPost, "/v1/manual-load/daily-upsert", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 got %d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("expected daily upsert job to be called")
	}
}

func TestScrapeDailyUpsertEndpointTriggersConfiguredJob(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	called := make(chan struct{}, 1)
	server.SetDailyUpsertJob(func() {
		called <- struct{}{}
	})
	r := server.Router()

	req := httptest.NewRequest(http.MethodPost, "/v1/scrape/daily-upsert", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202 got %d body=%s", w.Code, w.Body.String())
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("expected daily upsert job to be called")
	}
}

func TestDailyUpsertCronEndpointRequiresConfiguredJob(t *testing.T) {
	cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 60}
	server := NewServer(cfg, zap.NewNop(), scrape.Service{}, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)
	r := server.Router()

	req := httptest.NewRequest(http.MethodPost, "/v1/cron/daily-upsert", nil)
	req.Header.Set("X-Service-Key", "k")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 got %d body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("JOB_NOT_CONFIGURED")) {
		t.Fatalf("expected JOB_NOT_CONFIGURED response: %s", w.Body.String())
	}
}

func TestApplyCrawlLimits_UsesDefaultsAndOverrides(t *testing.T) {
	srv := NewServer(config.Config{
		DefaultMaxPages:          20,
		DefaultMaxScrollAttempts: 8,
		DefaultMaxLoadMoreClicks: 20,
		DefaultMaxItems:          200,
	}, zap.NewNop(), scrape.Service{}, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil)

	site := config.SiteConfig{}
	site.ListPage.CardSelector = ".vehicle-card"
	site = srv.applyCrawlLimits(site, &ScrapeOptions{
		MaxPages:          5,
		MaxScrollAttempts: 3,
		MaxLoadMoreClicks: 9,
		MaxItems:          50,
	})

	if site.ListPage.Pagination.MaxPages != 5 {
		t.Fatalf("expected maxPages override to apply, got %d", site.ListPage.Pagination.MaxPages)
	}
	if site.ListPage.Pagination.ScrollMaxAttempts != 3 {
		t.Fatalf("expected maxScrollAttempts override to apply, got %d", site.ListPage.Pagination.ScrollMaxAttempts)
	}
	if site.ListPage.Pagination.ClickMaxAttempts != 9 {
		t.Fatalf("expected maxLoadMoreClicks override to apply, got %d", site.ListPage.Pagination.ClickMaxAttempts)
	}
	if site.ListPage.MaxItems != 50 {
		t.Fatalf("expected maxItems override to apply, got %d", site.ListPage.MaxItems)
	}
}

func TestScrapeOncePreviewCacheIsolation(t *testing.T) {
	list, err := os.ReadFile("../../test/fixtures/inventory_list.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		first, second int
		exact         bool
	}{
		{"preview first", 1, 0, false},
		{"full first on exact URL", 0, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.Config{ServiceKey: "k", RequestBodyLimitMB: 2, RateLimitRPS: 20, RateLimitBurst: 20, DefaultRunTimeoutSec: 10, ScrapeMaxAttempts: 1}
			svc := scrape.Service{Fetcher: fixtureFetcher{list: string(list)}, Extractors: []scrape.Extractor{scrape.DOMExtractor{}}}
			router := NewServer(cfg, zap.NewNop(), svc, config.Loader{}, store.NewMemoryResultStore(), testMetrics(), nil, nil, nil).Router()
			site := config.SiteConfig{}
			site.ListPage.CardSelector = ".vehicle-card"
			site.ListPage.TitleSelector = "h2"
			site.ListPage.StockSelector = ".stock"
			site.ListPage.URLSelector = "a"
			site.DetailPage.Skip = true
			run := func(endpoint string, limit int) string {
				t.Helper()
				payload := ScrapeOnceRequest{DealershipID: "dealer", SourceURL: "https://dealer.test/inventory", SiteConfig: &site}
				want := 2
				if limit > 0 {
					payload.Options = &ScrapeOptions{MaxItems: limit}
					want = limit
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/scrape/"+endpoint, bytes.NewReader(body))
				req.Header.Set("X-Service-Key", "k")
				if tc.exact {
					req.Header.Set("X-TTS-Exact-Inventory-Page", "1")
				}
				w := httptest.NewRecorder()
				router.ServeHTTP(w, req)
				var response struct{ Result model.ScrapeResult }
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Result.Status != model.RunStatusSuccess || response.Result.ResultID == "" {
					t.Fatalf("%s: %d %s", endpoint, w.Code, w.Body.String())
				}
				if got := len(response.Result.Items); got != want {
					t.Fatalf("maxItems=%d returned %d items, want %d", limit, got, want)
				}
				return response.Result.ResultID
			}
			first := run("once-and-result", tc.first)
			second := run("once-and-result", tc.second)
			if first == second || run("once", tc.first) != first || run("once", tc.second) != second {
				t.Fatal("expected two independent cached results across both endpoints")
			}
		})
	}
}
