package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/api"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/discovery"
	"github.com/drewlesueur/tts-inventory-getter/internal/inventoryapi"
	"github.com/drewlesueur/tts-inventory-getter/internal/metrics"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/drewlesueur/tts-inventory-getter/internal/store"
	"go.uber.org/zap"
)

const frankmanSource = "https://frankmanmotors.com/inventory"
const frankmanCertifiedSource = frankmanSource + "?condition=certified"

var frankmanTestMetrics = sync.OnceValue(metrics.New)

func TestScheduledFrankmanDelegatesWithDefaultKey(t *testing.T) {
	const key = "replace-with-strong-key"
	const unrelated = "https://example.test/inventory"
	pages := []inventoryapi.PageEntry{
		{AccountID: "daily", DealershipID: "daily", URL: frankmanSource, PullScheduledFrankman: true, ScrapeFrequencyMinutes: 1440},
		{AccountID: "weekly", DealershipID: "weekly", URL: frankmanCertifiedSource, PullScheduledFrankman: true, ScrapeFrequencyMinutes: 10080},
		{AccountID: "other", DealershipID: "other", URL: unrelated, PullScheduledFrankman: true, ScrapeFrequencyMinutes: 1440},
	}
	type importRequest struct {
		AccountID         string `json:"accountID"`
		DealershipID      string `json:"dealershipId"`
		Source            string `json:"activitySourceUrl"`
		Trigger           string `json:"activityTrigger"`
		Pull              bool   `json:"pullScheduledFrankman"`
		Items             []model.InventoryItem `json:"items"`
		Receipt           string `json:"frankmanReceipt"`
	}
	imports := make(chan importRequest, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Key") != key {
			t.Error("missing service key")
		}
		switch r.URL.Path {
		case "/api/inventory/sources":
			json.NewEncoder(w).Encode(map[string]interface{}{"status": 200, "data": pages})
			return
		case "/upsertAccountInventory":
			var request importRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			imports <- request
		case "/api/inventory/activity":
		default:
			t.Errorf("unexpected route: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"status":200}`)
	}))
	defer server.Close()
	client := &inventoryapi.Client{BaseURL: server.URL, ServiceKey: key, HTTPClient: server.Client()}
	cfg := config.Config{ServiceKey: key, CacheOnlyURLs: []string{unrelated}}
	st := store.NewMemoryResultStore()
	if err := st.UpsertCachedInventory(context.Background(), store.CachedInventory{
		SourceURL: unrelated, Items: []model.InventoryItem{{StockID: "CACHED"}}, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	logger, loader := zap.NewNop(), config.NewLoader(t.TempDir())
	runDailyUpsert(logger, cfg, scrape.Service{}, loader, nil, st, client)
	runWeeklyUpsert(logger, cfg, scrape.Service{}, loader, nil, st, client)
	if len(imports) != len(pages) {
		t.Fatalf("got %d imports, want %d", len(imports), len(pages))
	}
	for _, i := range []int{0, 2, 1} {
		page, request := pages[i], <-imports
		if request.AccountID != page.AccountID || request.DealershipID != page.DealershipID ||
			request.Source != page.URL || request.Trigger != "scheduled" || request.Receipt != "" {
			t.Fatalf("unexpected import for %s: %+v", page.AccountID, request)
		}
		if i == 2 {
			if request.Pull || len(request.Items) != 1 || request.Items[0].StockID != "CACHED" {
				t.Fatal("ordinary scheduled import changed")
			}
		} else if !request.Pull || len(request.Items) != 0 {
			t.Fatal("scheduled Frankman import must let TapToSign read the rows")
		}
	}
}

func TestFrankmanPreviewAndScheduledImport(t *testing.T) {
	snapshot := []byte(`{
		"count":2,"vehicles":[
			{"vin":"1FTFW1ED0PFA90726","stock":"A-1","fmc_certified":true,"url":"https://frankmanmotors.com/listing/1ftfw1ed0pfa90726/","image":"https://example.test/car.jpg"},
			{"vin":"3FTTW8F94PRA05714","stock":"A-2","fmc_certified":false,"url":"https://frankmanmotors.com/listing/3fttw8f94pra05714/"}]
	}`)
	if path := os.Getenv("FRANKMAN_TEST_SNAPSHOT"); path != "" {
		var err error
		snapshot, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	var feed struct {
		Generated string                       `json:"generated"`
		Count     int                          `json:"count"`
		Vehicles  []map[string]json.RawMessage `json:"vehicles"`
	}
	if err := json.Unmarshal(snapshot, &feed); err != nil {
		t.Fatal(err)
	}
	expected := map[string]map[string]string{
		frankmanSource:          {},
		frankmanCertifiedSource: {},
	}
	for _, row := range feed.Vehicles {
		var vin, stock string
		if json.Unmarshal(row["vin"], &vin) != nil || json.Unmarshal(row["stock"], &stock) != nil {
			t.Fatal("invalid replay snapshot identity")
		}
		vin, stock = strings.ToUpper(strings.TrimSpace(vin)), strings.TrimSpace(stock)
		expected[frankmanSource][vin] = stock
		if string(row["fmc_certified"]) == "true" {
			expected[frankmanCertifiedSource][vin] = stock
		}
	}
	if len(expected[frankmanSource]) != feed.Count || len(expected[frankmanCertifiedSource]) == 0 {
		t.Fatal("expected a complete snapshot with certified inventory")
	}
	// Use the captured rows as-is and renew only the publisher timestamp for the
	// successful replay. The unchanged provider timestamp is tested separately.
	originalTimestamp := feed.Generated
	feed.Generated = time.Now().UTC().Format(time.RFC3339)
	encode := func() []byte {
		t.Helper()
		body, err := json.Marshal(feed)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	var response atomic.Value
	response.Store(encode())
	var fetches atomic.Int64
	originalTransport := http.DefaultTransport
	http.DefaultTransport = stockFixtureTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://frankmanmotors.com/ai/inventory.json" {
			return originalTransport.RoundTrip(req)
		}
		fetches.Add(1)
		if req.Method != http.MethodGet || req.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("expected a fresh feed request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(response.Load().([]byte)))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	const unrelatedSource = "https://www.jjsadobeauto.com/cars-for-sale"
	const serviceKey = "fixture-key"
	ctx := context.Background()
	st := store.NewMemoryResultStore()
	pages := []inventoryapi.PageEntry{
		{AccountID: "cert-daily", DealershipID: "cert-daily", URL: frankmanCertifiedSource, ScrapeFrequencyMinutes: 1440},
		{AccountID: "full-daily", DealershipID: "full-daily", URL: frankmanSource, ScrapeFrequencyMinutes: 1440},
		{AccountID: "cert-weekly", DealershipID: "cert-weekly", URL: frankmanCertifiedSource, ScrapeFrequencyMinutes: 10080},
		{AccountID: "full-weekly", DealershipID: "full-weekly", URL: frankmanSource, ScrapeFrequencyMinutes: 10080},
		{AccountID: "unrelated", DealershipID: "unrelated", URL: unrelatedSource, ScrapeFrequencyMinutes: 1440},
	}
	type savedInventory struct {
		AccountID   string                `json:"accountID"`
		Dealership  string                `json:"dealershipId"`
		Source      string                `json:"activitySourceUrl"`
		Items       []model.InventoryItem `json:"items"`
		Receipt     string                `json:"frankmanReceipt"`
	}
	imports := make(chan savedInventory, 32)
	var pauseUntil atomic.Int64
	var freshBeforePause atomic.Bool
	importReceiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("X-Service-Key") != serviceKey {
			t.Error("missing service key")
		}
		switch req.URL.Path {
		case "/api/inventory/sources":
			json.NewEncoder(w).Encode(map[string]any{"status": 200, "data": pages})
		case "/upsertAccountInventory":
			var imported savedInventory
			if err := json.NewDecoder(req.Body).Decode(&imported); err != nil {
				t.Error(err)
			}
			imports <- imported
			io.WriteString(w, `{"status":200}`)
		case "/api/inventory/activity":
			if until := pauseUntil.Swap(0); until != 0 {
				var report struct {
					Event inventoryapi.Activity `json:"event"`
				}
				if err := json.NewDecoder(req.Body).Decode(&report); err != nil {
					t.Error(err)
				}
				freshBeforePause.Store(report.Event.Status == "success")
				if delay := time.Until(time.Unix(0, until)); delay > 0 {
					time.Sleep(delay)
				}
			}
			io.WriteString(w, `{"status":200}`)
		default:
			t.Errorf("unexpected TapToSign fixture route: %s", req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer importReceiver.Close()

	for _, source := range []string{frankmanSource, frankmanCertifiedSource, unrelatedSource} {
		if err := st.UpsertCachedInventory(ctx, store.CachedInventory{
			SourceURL: source, Items: []model.InventoryItem{{StockID: "LEGACY"}}, UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL: source}); err != nil {
			t.Fatal(err)
		}
	}
	for i, source := range []string{frankmanSource, frankmanCertifiedSource} {
		now := time.Now().UTC()
		if err := st.UpsertResult(ctx, model.ScrapeResult{
			ResultID: []string{"legacy-full", "legacy-certified"}[i], DealershipID: "preview", SourceURL: source, Status: model.RunStatusSuccess,
			IdempotencyKey: "scrape-once-cache|preview|" + source, StartedAt: now, FinishedAt: now,
			Items: []model.InventoryItem{{StockID: "LEGACY"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Config{
		ServiceKey: serviceKey, RequestBodyLimitMB: 2, RateLimitRPS: 100, RateLimitBurst: 100,
		DefaultRunTimeoutSec: 10, CacheOnlyURLs: []string{frankmanSource, frankmanCertifiedSource, unrelatedSource},
	}
	logger := zap.NewNop()
	loader := config.NewLoader(t.TempDir())
	client := &inventoryapi.Client{BaseURL: importReceiver.URL, ServiceKey: serviceKey, HTTPClient: importReceiver.Client()}
	scraper := scrape.Service{}
	router := api.NewServer(cfg, logger, scraper, loader, st, frankmanTestMetrics(), nil, client, nil).Router()
	request := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("X-Service-Key", serviceKey)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	legacy := request(http.MethodGet, "/v1/results/legacy-full", nil)
	var legacyResponse struct {
		Result model.ScrapeResult `json:"result"`
	}
	if legacy.Code != http.StatusOK || json.Unmarshal(legacy.Body.Bytes(), &legacyResponse) != nil ||
		legacyResponse.Result.Status != model.RunStatusFailed || len(legacyResponse.Result.Items) != 0 {
		t.Fatalf("older unverified result returned preview rows: %s", legacy.Body)
	}
	if err := st.UpsertResult(ctx, model.ScrapeResult{
		ResultID: "retry-fixture", SourceURL: frankmanCertifiedSource, Status: model.RunStatusFailed,
		ProgressStage: "retry_wait", IsRetrying: true, LastError: "temporary feed failure",
	}); err != nil {
		t.Fatal(err)
	}
	retry := request(http.MethodGet, "/v1/results/retry-fixture", nil)
	var progress struct {
		Status model.RunStatus    `json:"resultStatus"`
		Result model.ScrapeResult `json:"result"`
	}
	if retry.Code != http.StatusOK || json.Unmarshal(retry.Body.Bytes(), &progress) != nil ||
		progress.Status != model.RunStatusRunning || progress.Result.Status != model.RunStatusRunning ||
		progress.Result.ProgressStage != "retry_wait" || len(progress.Result.Items) > 0 {
		t.Fatalf("retry should remain in progress for the preview: %s", retry.Body.String())
	}
	var lastPreviewID string
	runDirect := func(source string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"dealershipId": "preview", "url": source})
		return request(http.MethodPost, "/v1/scrape/run", body)
	}
	checkDirectFailure := func(source string, reason string) {
		t.Helper()
		res := runDirect(source)
		var result struct {
			Status string `json:"status"`
			Items []model.InventoryItem `json:"items"`
			Error struct {
				Code string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if res.Code != http.StatusBadGateway || json.Unmarshal(res.Body.Bytes(), &result) != nil ||
			result.Status != "error" || len(result.Items) != 0 || result.Error.Code != "FRANKMAN_FEED_FAILED" ||
			!strings.Contains(result.Error.Message, reason) {
			t.Fatalf("invalid direct scrape failure for %s: %d %s", source, res.Code, res.Body.String())
		}
	}
	preview := func(source string) model.ScrapeResult {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"dealershipId": "preview", "sourceUrl": source})
		res := request(http.MethodPost, "/v1/scrape/once", body)
		var result struct {
			ID     string             `json:"resultId"`
			Result model.ScrapeResult `json:"result"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if source == unrelatedSource && res.Code == http.StatusOK {
			return result.Result
		}
		if res.Code != http.StatusAccepted || result.ID == "" || result.ID == lastPreviewID {
			t.Fatalf("expected a new Getter run for %s, got %d: %s", source, res.Code, res.Body.String())
		}
		lastPreviewID = result.ID
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			res = request(http.MethodGet, "/v1/results/"+result.ID, nil)
			if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || res.Code != http.StatusOK {
				t.Fatalf("invalid poll response: %d, %s, %v", res.Code, res.Body.String(), err)
			}
			if result.Result.Status != "" && result.Result.Status != model.RunStatusRunning && !result.Result.IsRetrying {
				return result.Result
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("preview timed out for %s", source)
		return model.ScrapeResult{}
	}
	checkItems := func(source string, items []model.InventoryItem) {
		t.Helper()
		actual := make(map[string]string, len(items))
		if source == unrelatedSource {
			if len(items) != 1 || items[0].StockID != "LEGACY" {
				t.Fatalf("unrelated source cache behavior changed: %+v", items)
			}
			return
		}
		for _, item := range items {
			actual[item.VIN] = item.StockID
			if item.PrimaryImage != item.Image {
				t.Fatalf("legacy manual image field changed for stock %q", item.StockID)
			}
		}
		if len(items) != len(expected[source]) || !reflect.DeepEqual(actual, expected[source]) {
			t.Fatalf("%s: got %d rows, expected %d matching identities", source, len(items), len(expected[source]))
		}
	}
	replaySchedules := func() []savedInventory {
		runDailyUpsert(logger, cfg, scraper, loader, nil, st, client)
		runWeeklyUpsert(logger, cfg, scraper, loader, nil, st, client)
		var saved []savedInventory
		for len(imports) > 0 {
			saved = append(saved, <-imports)
		}
		return saved
	}
	for _, source := range []string{frankmanCertifiedSource, frankmanSource, unrelatedSource} {
		result := preview(source)
		if result.Status != model.RunStatusSuccess || result.ErrorCount != 0 {
			t.Fatalf("preview failed for %s: %s", source, result.FailureReason)
		}
		checkItems(source, result.Items)
		if source != unrelatedSource && (result.Diagnostics == nil || result.Diagnostics.FrankmanReceipt == "" || result.Diagnostics.FrankmanValidUntil == nil) {
			t.Fatalf("missing verified snapshot in preview for %s", source)
		}
		t.Logf("manual preview %s: %d", source, len(result.Items))
	}
	saved := replaySchedules()
	if len(saved) != len(pages) || fetches.Load() != 6 {
		t.Fatalf("expected five imports and six fresh Frankman requests, got %d imports and %d requests", len(saved), fetches.Load())
	}
	for i, imported := range saved {
		page := pages[i]
		if i == 2 {
			page = pages[4]
		} else if i > 2 {
			page = pages[i-1]
		}
		if imported.AccountID != page.AccountID || imported.Dealership != page.DealershipID || imported.Source != page.URL {
			t.Fatalf("scheduled import scope changed: got %+v for %s", imported, page.AccountID)
		}
		checkItems(imported.Source, imported.Items)
		if (imported.Receipt != "") != (imported.Source != unrelatedSource) {
			t.Fatalf("unexpected receipt presence for %s", imported.Source)
		}
		t.Logf("scheduled %s: %d", page.DealershipID, len(imported.Items))
	}
	for _, source := range []string{frankmanSource, frankmanCertifiedSource, unrelatedSource} {
		res := runDirect(source)
		var result struct {
			Source string `json:"source"`
			Items []model.InventoryItem `json:"items"`
			VerifiedCount *int `json:"verifiedCount"`
			FrankmanValidUntil *time.Time `json:"frankmanValidUntil"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatalf("direct scrape %s failed: %d %s", source, res.Code, res.Body.String())
		}
		checkItems(source, result.Items)
		if source == unrelatedSource && result.Source != "cache" {
			t.Fatalf("unrelated direct scrape skipped cache: %s", res.Body.String())
		}
		if source != unrelatedSource && (result.VerifiedCount == nil || *result.VerifiedCount != len(result.Items) ||
			result.FrankmanValidUntil == nil || !time.Now().Before(*result.FrankmanValidUntil)) {
			t.Fatalf("direct Frankman scrape lacked valid proof: %s", res.Body.String())
		}
		t.Logf("direct scrape %s: %d", source, len(result.Items))
	}

	// A stale but structurally complete snapshot must fail both pull scopes.
	feed.Generated = originalTimestamp
	if generated, err := time.Parse(time.RFC3339, feed.Generated); err != nil || time.Since(generated) <= 48*time.Hour {
		feed.Generated = time.Now().Add(-49 * time.Hour).UTC().Format(time.RFC3339)
	}
	response.Store(encode())
	for _, source := range []string{frankmanSource, frankmanCertifiedSource} {
		checkDirectFailure(source, "48 hours old")
		result := preview(source)
		if result.Status != model.RunStatusFailed || len(result.Items) != 0 || !strings.Contains(result.FailureReason, "48 hours old") {
			t.Fatalf("stale feed reached %s preview: %+v", source, result)
		}
	}
	saved = replaySchedules()
	if len(saved) != 1 || saved[0].Source != unrelatedSource {
		t.Fatal("stale Frankman rows reached scheduled import")
	}

	feed.Generated = time.Now().UTC().Format(time.RFC3339)
	feed.Count++
	response.Store(encode())
	for _, source := range []string{frankmanSource, frankmanCertifiedSource} {
		checkDirectFailure(source, "reports a count")
		if result := preview(source); result.Status != model.RunStatusFailed || len(result.Items) != 0 {
			t.Fatalf("incomplete feed reached %s preview", source)
		}
	}
	saved = replaySchedules()
	if len(saved) != 1 || saved[0].Source != unrelatedSource {
		t.Fatal("incomplete Frankman rows reached scheduled import")
	}

	feed.Count--
	delete(feed.Vehicles[0], "fmc_certified")
	feed.Vehicles[1]["fmc_certified"] = json.RawMessage(`"true"`)
	response.Store(encode())
	certified := preview(frankmanCertifiedSource)
	if certified.Status != model.RunStatusFailed || len(certified.Items) != 0 || !strings.Contains(certified.FailureReason, "FMC Certified status") {
		t.Fatalf("invalid certification reached the certified preview: %+v", certified)
	}
	full := preview(frankmanSource)
	if full.Status != model.RunStatusSuccess {
		t.Fatalf("unfiltered preview rejected certification metadata: %s", full.FailureReason)
	}
	checkItems(frankmanSource, full.Items)
	saved = replaySchedules()
	if len(saved) != 3 || saved[0].AccountID != "full-daily" || saved[1].Source != unrelatedSource || saved[2].AccountID != "full-weekly" {
		t.Fatal("certification metadata changed the wrong scheduled import scope")
	}
	checkItems(frankmanSource, saved[0].Items)
	checkItems(frankmanSource, saved[2].Items)

	// Let a valid scrape age during the scheduled collection phase, before
	// the job is allowed to send its import payload.
	for _, schedule := range []func(*zap.Logger, config.Config, scrape.Service, config.Loader, *discovery.Client, store.ResultStore, *inventoryapi.Client){runDailyUpsert, runWeeklyUpsert} {
		deadline := time.Now().Add(time.Second)
		feed.Generated = deadline.Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
		feed.Vehicles[0]["fmc_certified"] = json.RawMessage(`true`)
		feed.Vehicles[1]["fmc_certified"] = json.RawMessage(`false`)
		response.Store(encode())
		pauseUntil.Store(deadline.Add(time.Millisecond).UnixNano())
		freshBeforePause.Store(false)
		schedule(logger, cfg, scraper, loader, nil, st, client)
		if !freshBeforePause.Load() {
			t.Fatal("feed was already stale at scrape time")
		}
		for len(imports) > 0 {
			if saved := <-imports; saved.Source != unrelatedSource {
				t.Fatal("snapshot expired while waiting for scheduled import but still reached the importer")
			}
		}
	}
}
