package sites

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
)

type northshoreHTTPFixture struct{ listingPages }

func (f northshoreHTTPFixture) FetchWithCookie(ctx context.Context, url, _ string) (string, error) {
	return f.Fetch(ctx, url)
}

type northshoreBrowserFixture struct {
	pages listingPages
	urls  []string
}

func (b *northshoreBrowserFixture) Render(ctx context.Context, url string, _ config.SiteConfig) (string, error) {
	b.urls = append(b.urls, url)
	return b.pages.Fetch(ctx, url)
}

func TestNorthshoreInventory(t *testing.T) {
	const source = "https://www.northshoreag.com/"
	const listing = source + "chattanooga-inventory.aspx"
	const next = source + "inventory.aspx?_new=true&_used=true&_location=14346&_page=2"
	const wrongLot = "/inventory.aspx?_new=true&_used=true&_location=13828&_page=2"
	card := func(stock, vin, askingPrice string) string {
		return fmt.Sprintf(`<section id="srp-vehicle-list"><div class="ebiz-viewport-item" vin-number="%[2]s">
		<h2 class="ebiz-vdp-title"><a href="/details-2024-acura-%[1]s.html">2024 Acura TLX</a></h2>
		<div class="stock">Stock #: %[1]s</div><div class="vin">VIN #: %[2]s</div>
		<div class="mileage-units">Miles: 29,914</div>
		<h3>Original MSRP $51,000</h3>
		<div class="price-item active"><div class="price-label">MSRP</div><h4>$51,000</h4></div>
		<div class="price-item active"><div class="price-label">Asking Price</div><h4>%[3]s</h4></div>
		<img class="srp-vehicle-photo" src="/car-%[1]s.jpg"></div></section>`, stock, vin, askingPrice)
	}
	first := `<section id="page-title"><h1>2 Used Vehicles For Sale <span>Serving Chattanooga, TN</span></h1></section>
	<li><a href="/finance">Finance</a></li><a title="Next Page" href="` + wrongLot + `">Next</a>
	<a title="Next Page" href="` + next + `">Next</a>` + card("2694", "19UUB6F5XRA001909", "$37,181")
	last := `<div class="pagination-control"><ul><li class="active">2</li></ul></div>` + card("2565", "SCFRMFCW4KGM05966", "Call for Price")
	ctx := context.Background()
	loader := config.NewLoader("../../configs/sites")
	site, err := (Resolver{Loader: loader}).Resolve(ctx, "fixture", source)
	if err != nil || site.BaseURL != listing {
		t.Fatalf("resolve Northshore from homepage: %s, %v", site.BaseURL, err)
	}
	pages := listingPages{
		listing:                                 first,
		next:                                    "<html>Response without inventory cards</html>",
		source + "details-2024-acura-2565.html": `<p>Original MSRP $51,000</p>`,
	}
	browser := &northshoreBrowserFixture{pages: listingPages{next: last}}
	python := &scrape.CurlFetcher{Fallback: northshoreHTTPFixture{pages}}
	enrichment := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"output":[{"content":[{"type":"output_text","text":"{\"color\":\"Blue\",\"price\":\"$51,000\",\"vehicleListPrice\":\"$51,000\"}"}]}]}`)
	}))
	defer enrichment.Close()
	service := scrape.Service{
		NorthshoreBrowser:  browser,
		Fetcher:            python,
		DetailFetcher:      scrape.HTMLDetailFetcher{Fetcher: python},
		BatchDetailFetcher: &scrape.BatchDetailFetcher{},
		AIEnricher:         &scrape.AIEnricher{APIKey: "fixture", BaseURL: enrichment.URL, Client: enrichment.Client()},
		Extractors: []scrape.Extractor{
			scrape.LoopHTMLExtractor{}, scrape.DOMExtractor{}, scrape.NextDataExtractor{}, scrape.RegexExtractor{},
		},
	}
	result := service.ScrapeOnceWithOptions(ctx, source, site, scrape.Options{BrowserStrategy: "playwright_first", EnableAIEnrichment: true})
	if len(result.Errors) > 0 || result.AdvertisedTotal != 2 || len(result.Items) != 2 {
		t.Fatalf("expected two Northshore vehicles, got %d of %d: %v", len(result.Items), result.AdvertisedTotal, result.Errors)
	}
	if len(browser.urls) != 1 || browser.urls[0] != next {
		t.Fatalf("expected only page two to use Chromium, got %v", browser.urls)
	}
	item := result.Items[0]
	if item.VIN != "19UUB6F5XRA001909" || item.StockID != "2694" || item.Price != "$37,181" ||
		item.Mileage != "29,914" || item.URL != source+"details-2024-acura-2694.html" || item.PrimaryImage != source+"car-2694.jpg" ||
		result.Items[1].StockID != "2565" || result.Items[1].Color != "Blue" ||
		result.Items[1].Price != "" || result.Items[1].VehicleListPrice != "" {
		t.Fatalf("wrong listings: %+v", result.Items)
	}

	site.ListPage.MaxItems = 1
	preview := service.ScrapeOnce(ctx, source, site)
	if len(preview.Errors) > 0 || len(preview.Items) != 1 || preview.AdvertisedTotal != 2 {
		t.Fatalf("preview must still verify both pages: %d of %d, %v", len(preview.Items), preview.AdvertisedTotal, preview.Errors)
	}
	browser.pages[next] = `<div class="pagination-control"><ul><li class="active">1</li></ul></div>` + first
	partial := service.ScrapeOnce(ctx, source, site)
	if len(partial.Items) != 0 || len(partial.Errors) != 2 ||
		partial.Errors[0].Code != "PAGINATION_FETCH_FAILED" || partial.Errors[1].Code != "INCOMPLETE_INVENTORY" {
		t.Fatalf("repeated page should fail without returning a partial inventory: %d items, %v", len(partial.Items), partial.Errors)
	}
}

func TestNorthshoreAvailabilityInPriceBlock(t *testing.T) {
	const listing = "https://www.northshoreag.com/chattanooga-inventory.aspx"
	site, err := InventoryTemplate(config.NewLoader("../../configs/sites"), listing)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"Sold", "Sale Pending"} {
		t.Run(status, func(t *testing.T) {
			html := fmt.Sprintf(`<div id="srp-vehicle-list"><div class="ebiz-viewport-item" vin-number="19UUB6F5XRA001909">
				<h2 class="ebiz-vdp-title"><a href="/details-2024-acura-2694.html">2024 Acura TLX</a></h2>
				<div class="stock">Stock #: 2694</div><div class="vin">VIN #: 19UUB6F5XRA001909</div>
				<h3>Original MSRP $51,000</h3>
				<div class="price-item active mt-3 mt-md-0"><h4>%s</h4></div>
			</div></div>`, status)
			items, errs := (scrape.DOMExtractor{}).Extract(context.Background(), html, listing, site)
			if len(errs) != 0 || len(items) != 1 || items[0].Price != status {
				t.Fatalf("expected price field %q, got %+v and errors %v", status, items, errs)
			}
		})
	}
}
