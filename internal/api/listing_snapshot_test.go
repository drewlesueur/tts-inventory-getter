package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/drewlesueur/tts-inventory-getter/internal/sites"
	"github.com/drewlesueur/tts-inventory-getter/internal/store"
	"go.uber.org/zap"
)

type gridFixture struct{ repeat bool }

func (g *gridFixture) Fetch(_ context.Context, u string) (string, error) {
	page := 1
	if strings.Contains(u, "page=2") && !g.repeat { page = 2 }
	return fmt.Sprintf(`<div class="grid-view-card"><a href="/vdp/123%d/car"><h4 class="vehicleTitle">2024 Nissan Sentra</h4></a>
		<p class="i13r_optVin">VIN: 1HGCM82633A00000%d</p><p class="i13r_optStock">Stock #: STK%d</p></div>
		<span class="pager-summary">Page: %d of 2 (2 vehicles)</span>`, page, page, page, page), nil
}

func TestListingSnapshots(t *testing.T) {
	cfg := config.Config{ServiceKey:"fixture", RequestBodyLimitMB:2, RateLimitRPS:30, RateLimitBurst:30, DefaultRunTimeoutSec:10, ScrapeMaxAttempts:1}
	st := store.NewMemoryResultStore()
	grid := &gridFixture{}
	svc := scrape.Service{Fetcher:grid, Extractors:[]scrape.Extractor{scrape.DOMExtractor{}}}
	router := NewServer(cfg, zap.NewNop(), svc, config.NewLoader("../../configs/sites"), st, testMetrics(), nil, nil, nil).Router()
	old := http.DefaultTransport
	defer func(){ http.DefaultTransport = old }()
	exact := true
	http.DefaultTransport = stockPullTransport(func(r *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"nbHits":2,"nbPages":1,"page":0,"exhaustiveNbHits":%t,"hits":[
			{"vin":"1HGCM82633A000001","stock_number":"STK1","dealer_ids":[3433],"car_condition":"New","make_year":2024,"make":"Nissan","model":"Sentra"},
			{"vin":"1HGCM82633A000002","stock_number":"STK2","dealer_ids":[3433],"car_condition":"New","make_year":2024,"make":"Nissan","model":"Sentra"}]}`, exact)
		return &http.Response{StatusCode:200, Body:io.NopCloser(strings.NewReader(body))}, nil
	})
	for _, source := range []string{"https://fiuzamotors.com/newandusedcars?clearall=1", config.BentonNewInventory} {
		grid.repeat, exact = false, true
		ctx := context.Background()
		if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL:source}); err != nil {
			t.Fatal(err)
		}
		cached := store.CachedInventory{SourceURL:source, Items:[]model.InventoryItem{{StockID:"OLD"}}, UpdatedAt:time.Now()}
		if err := st.UpsertCachedInventory(ctx, cached); err != nil {
			t.Fatal(err)
		}
		request := func(path string, limit int) ([]model.InventoryItem, int) {
			t.Helper()
			field := "sourceUrl"
			if path == "run" { field = "url" }
			body, _ := json.Marshal(map[string]any{"dealershipId":"fixture",field:source,"options":map[string]int{"maxItems":limit}})
			r := httptest.NewRequest("POST","/v1/scrape/"+path,bytes.NewReader(body))
			r.Header.Set("X-Service-Key","fixture")
			r.Header.Set("Content-Type","application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w,r)
			var response struct {
				ResultID string
				Result model.ScrapeResult
				Items []model.InventoryItem
				VerifiedCount int
			}
			if w.Code >= 400 || json.Unmarshal(w.Body.Bytes(), &response) != nil { t.Fatalf("%s %d %.300s",path,w.Code,w.Body.String()) }
			if path == "once" {
				for deadline := time.Now().Add(8*time.Second); time.Now().Before(deadline); {
					record, err := st.GetResult(ctx,response.ResultID)
					if err != nil { t.Fatal(err) }
					if record.Status != model.RunStatusRunning { return record.Items, 0 }
					time.Sleep(10*time.Millisecond)
				}
				t.Fatal("manual preview did not finish")
			}
			if path == "once-and-result" { return response.Result.Items, 0 }
			return response.Items, response.VerifiedCount
		}
		for _, path := range []string{"once","once-and-result","run"} {
			items, count := request(path,0)
			if len(items)!=2 || items[0].StockID!="STK1" || items[1].VIN!="1HGCM82633A000002" || (path=="run" && count!=2) {
				t.Fatalf("%s %s got %d items, verified %d", source,path,len(items),count)
			}
		}
		if rows, count := request("run",1); len(rows)!=1 || count!=0 { t.Fatal("preview limit produced a verified snapshot") }
		grid.repeat, exact = true, false
		for _, path := range []string{"run", "once"} {
			if rows, count := request(path, 0); len(rows) != 0 || count != 0 {
				t.Fatalf("%s %s returned partial or cached inventory", source, path)
			}
		}
	}
}

func TestListingSnapshotsRejectOldTemplateCache(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{ServiceKey:"fixture", RequestBodyLimitMB:2, RateLimitRPS:30, RateLimitBurst:30}
	st := store.NewMemoryResultStore()
	loader := config.NewLoader(t.TempDir())
	router := NewServer(cfg, zap.NewNop(), scrape.Service{}, loader, st, testMetrics(), nil, nil, nil).Router()
	for _, source := range []string{"https://fiuzamotors.com/newandusedcars?clearall=1", config.BentonNewInventory} {
		legacy := config.SiteConfig{BaseURL:source}
		legacy.ListPage.CardSelector = ".old-selector"
		loader.Cache(sites.CacheKeyForSourceURL(source), legacy)
		items := []model.InventoryItem{{StockID:"OLD"}}
		if err := st.UpsertResult(ctx, model.ScrapeResult{
			ResultID:source, IdempotencyKey:scrapeOnceCacheKey("fixture", source),
			Status:model.RunStatusSuccess, FinishedAt:time.Now(), Items:items,
		}); err != nil { t.Fatal(err) }
		if err := st.FlagProtectedURL(ctx, store.ProtectedURL{SourceURL:source}); err != nil { t.Fatal(err) }
		if err := st.UpsertCachedInventory(ctx, store.CachedInventory{SourceURL:source, Items:items}); err != nil { t.Fatal(err) }
		for _, path := range []string{"once", "once-and-result", "run"} {
			field := "sourceUrl"
			if path == "run" { field = "url" }
			body, _ := json.Marshal(map[string]string{"dealershipId":"fixture",field:source})
			r := httptest.NewRequest(http.MethodPost, "/v1/scrape/"+path, bytes.NewReader(body))
			r.Header.Set("X-Service-Key", "fixture")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code < 400 || !strings.Contains(w.Body.String(), "template") {
				t.Fatalf("%s %s did not reject stale configuration: %d %.180s", source, path, w.Code, w.Body.String())
			}
		}
	}
}
