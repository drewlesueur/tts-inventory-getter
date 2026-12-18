package scrape

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func inventoryLinkTemplate(t *testing.T, name string) config.SiteConfig {
	t.Helper()
	c, err := config.NewLoader("../../configs/sites").LoadByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDealerCarSearchListVIN(t *testing.T) {
	for _, tc := range []struct{ name, source, card, title, prefix string }{
		{"url::www.saiautosale.com/inventory", "https://www.saiautosale.com/cars-for-sale", "v-card", "vehicleTitle", "i13r"},
		{"url::www.gbautosales.com/inventory", "https://www.gbautosales.com/inventory", "invMainCell", "i10r_vehicleTitle", "i10r"},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			c := inventoryLinkTemplate(t, tc.name)
			page := `<div class="` + tc.card + `"><div class="v-card-body"><a href="/vdp/125/car"><h4 class="` + tc.title + `">2021 Chevrolet Malibu</h4></a>
 <p class="` + tc.prefix + `_optVin"><label>VIN:</label>&nbsp;1G1ZD5ST7MF048526</p>
 <p class="` + tc.prefix + `_optStock"><label>Stock #:</label> 12345</p>
 <div class="price-down-payment">$500</div><div class="price-retail-price"><span class="price-price">$12,500</span></div>
 </div></div>`
			svc := Service{Fetcher: pageFetcher{map[string]string{c.BaseURL: page}}, Extractors: []Extractor{DOMExtractor{}}}
			result := svc.ScrapeOnce(context.Background(), tc.source, c)
			if len(result.Items) != 1 || len(result.Errors) != 0 {
				t.Fatalf("items=%d errors=%v", len(result.Items), result.Errors)
			}
			item := result.Items[0]
			if item.VIN != "1G1ZD5ST7MF048526" || item.StockID != "12345" || tc.prefix == "i13r" && item.Price != "$12,500" {
				t.Fatalf("wrong vehicle: %+v", item)
			}
		})
	}
}

func TestGoliathSitemapMatchesInventory(t *testing.T) {
	c := inventoryLinkTemplate(t, goliathSite)
	const detail = "https://www.tucsonusedcarsandtrucks.com/inventory/2003-toyota-4runner-123"
	const sitemap = "https://www.tucsonusedcarsandtrucks.com/sitemap/inventory-0.xml"
	pages := map[string]string{
		c.BaseURL: `<p data-slot="srp-results-count">1 result</p><article data-dealr-vehicle-id="123"></article>`,
		sitemap:   "<urlset><url><loc>" + detail + "</loc></url></urlset>",
		detail: `<h1 data-slot="vdp-vehicle-name">2003 Toyota 4Runner</h1><div data-dealr-vdp-price>$5,679</div>
 <table><tr data-field="vin"><td>JTEZT17R930009532</td></tr><tr data-field="stockNumber"><td>26176A</td></tr></table>`,
	}
	f := pageFetcher{pages}
	svc := Service{Fetcher: f, DetailFetcher: HTMLDetailFetcher{Fetcher: f}}
	run := func() RunResult { return svc.ScrapeOnce(context.Background(), c.BaseURL, c) }
	res := run()
	if len(res.Errors) != 0 || len(res.Items) != 1 || res.Items[0].StockID != "26176A" || res.Items[0].Price != "$5,679" {
		t.Fatalf("result %+v", res)
	}
	delete(pages, detail)
	if r := run(); len(r.Items) > 0 || len(r.Errors) == 0 {
		t.Fatal("missing detail accepted")
	}
	for _, bad := range []string{"<urlset/>", strings.Replace(pages[sitemap], "www.tucsonusedcarsandtrucks.com", "example.org", 1)} {
		pages[sitemap] = bad
		if r := run(); len(r.Errors) == 0 || r.Errors[0].Code != "INVENTORY_INDEX_FAILED" {
			t.Fatalf("bad sitemap accepted: %+v", r)
		}
	}
}

func TestLiftKitConflictsAndHiddenPrice(t *testing.T) {
	c := inventoryLinkTemplate(t, usedVWAudiSite)
	cars := []liftKitVehicle{
		{ID: "101", Status: "Used", Title: "2021 Chevrolet Malibu", Year: "2021", Make: "Chevrolet", Model: "Malibu", VIN: "1G1ZD5ST7MF048526", Stock: "101", Price: "10999.00", HidePrice: "1"},
		{ID: "102", Title: "Duplicate VIN", VIN: "JTEZT17R930009532", Stock: "102"},
		{ID: "103", Title: "Duplicate VIN", VIN: "JTEZT17R930009532", Stock: "103"},
		{ID: "104", Title: "Duplicate stock", VIN: "1GNALBEK1FZ143729", Stock: "A1"},
		{ID: "105", Title: "Duplicate stock", VIN: "YV4BR0DM1N1921220", Stock: "a1"},
	}
	data, _ := json.Marshal(cars)
	page := "<script>var $filteredVehicles = $vehicles = " + string(data) + "; render();</script>"
	if countCards(page, c.ListPage.CardSelector) == 0 {
		t.Fatal("inventory script not detected")
	}
	svc := Service{Fetcher: staticFetcher{page}}
	r := svc.ScrapeOnce(context.Background(), c.BaseURL, c)
	if len(r.Items) != 1 || len(r.Errors) != 1 || r.Items[0].Price != "" || !strings.HasSuffix(r.Items[0].URL, "/Used-2021-Chevrolet-Malibu/101") {
		t.Fatalf("result %+v", r)
	}
}

func TestGoliathRejectsMismatchedIndex(t *testing.T) {
	const entry = `<url><loc>https://www.tucsonusedcarsandtrucks.com/inventory/toyota-123</loc></url>`
	for _, tc := range []struct{ count, cards, entries string }{
		{"1", `<article data-dealr-vehicle-id="456"></article>`, entry},
		{"1", "", entry},
		{"2", `<article data-dealr-vehicle-id="123"></article>`, entry + strings.Replace(entry, "toyota", "ford", 1)},
	} {
		page := `<p data-slot="srp-results-count">` + tc.count + ` results</p>` + tc.cards
		if _, err := goliathListings(context.Background(), staticFetcher{"<urlset>" + tc.entries + "</urlset>"}, page); err == nil {
			t.Errorf("accepted inconsistent index for %s", page)
		}
	}
}

func TestGoliathPreviewLimit(t *testing.T) {
	c := inventoryLinkTemplate(t, goliathSite)
	c.ListPage.MaxItems = 1
	const first = "https://www.tucsonusedcarsandtrucks.com/inventory/toyota-123"
	const second = "https://www.tucsonusedcarsandtrucks.com/inventory/ford-456"
	const sitemap = "https://www.tucsonusedcarsandtrucks.com/sitemap/inventory-0.xml"
	pages := map[string]string{
		c.BaseURL: `<p data-slot="srp-results-count">2 results</p><article data-dealr-vehicle-id="456"></article>`,
		sitemap:   "<urlset><url><loc>" + first + "</loc></url><url><loc>" + second + "</loc></url></urlset>",
		first:     `<h1 data-slot="vdp-vehicle-name">2003 Toyota 4Runner</h1><table><tr data-field="vin"><td>JTEZT17R930009532</td></tr><tr data-field="stockNumber"><td>26176A</td></tr></table>`,
	}
	f := pageFetcher{pages}
	svc := Service{Fetcher: f, DetailFetcher: HTMLDetailFetcher{Fetcher: f}}
	r := svc.ScrapeOnce(context.Background(), c.BaseURL, c)
	if len(r.Errors) > 0 || len(r.Items) != 1 || r.Items[0].URL != first || r.AdvertisedTotal != 2 {
		t.Fatalf("preview should only fetch first detail, got %d of %d, errors %v", len(r.Items), r.AdvertisedTotal, r.Errors)
	}
	delete(pages, first)
	if r := svc.ScrapeOnce(context.Background(), c.BaseURL, c); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Fatal("accepted incomplete preview")
	}
}

func TestLiftKitPreviewLimit(t *testing.T) {
	c := inventoryLinkTemplate(t, usedVWAudiSite)
	c.ListPage.MaxItems = 1
	data, _ := json.Marshal([]liftKitVehicle{
		{ID: "101", Title: "2021 Chevrolet Malibu", VIN: "1G1ZD5ST7MF048526", Stock: "101"},
		{ID: "102", Title: "2003 Toyota 4Runner", VIN: "JTEZT17R930009532", Stock: "102"},
	})
	svc := Service{Fetcher: staticFetcher{"<script>var $vehicles = " + string(data) + ";</script>"}}
	r := svc.ScrapeOnce(context.Background(), c.BaseURL, c)
	if len(r.Errors) > 0 || len(r.Items) != 1 || r.Items[0].StockID != "101" {
		t.Fatalf("expected first vehicle only, got %d, errors %v", len(r.Items), r.Errors)
	}
}
