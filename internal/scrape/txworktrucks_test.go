package scrape

import (
	"context"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestTXWorkTrucksHTTPInventory(t *testing.T) {
	site, err := config.NewLoader("../../configs/sites").LoadByName("url::txworktrucks.com/all-inventory")
	if err != nil {
		t.Fatal(err)
	}
	const vehicle = "https://txworktrucks.com/vehicle/931b339e-c314-4829-b8a3-eae894359661"
	const listing = `<nav class="txw-inv__stock"><ul>
		<li><a href="` + vehicle + `">Luxury Conversion Van</a></li>
		<li><a href="/contact">Contact us</a></li>
	</ul></nav>`
	const detail = `<script type="application/ld+json">{"@graph":[
		{"@type":"AutoDealer","image":"logo.jpg"},
		{"@type":"Car","vehicleIdentificationNumber":"3GCPDAEK9PG338456","brand":{"name":"Chevrolet"},"model":"Silverado","vehicleModelDate":"2023"},
		{"@type":"Car","vehicleIdentificationNumber":"1GBFG154X81127050","brand":{"name":"Chevrolet"},"model":"1500 Extended Cab","vehicleModelDate":"2008","image":["https://cdn.test/van.jpg"]}
	]}</script>
	<p class="txw-vdp__price-value">$16,995</p>
	<div class="txw-vdp__spec--vin"><p class="txw-vdp__spec-value">1GBFG154X81127050</p></div>
	<div class="txw-vdp__spec--stock"><p class="txw-vdp__spec-value">1127050</p></div>
	<div class="txw-vdp__spec--mileage"><p>MILEAGE</p><p class="txw-vdp__spec-value">96,183 Mi</p></div>
	<button class="txw-vdp__slide"><img src="https://cdn.test/van.jpg"></button>
	<img src="https://cdn.test/banner.jpg">`
	browser := &fallbackBrowser{}
	service := Service{
		Browser:       browser,
		Fetcher:       cookieAwareStaticFetcher{html: listing},
		DetailFetcher: HTMLDetailFetcher{Fetcher: pageFetcher{pages: map[string]string{vehicle: detail}}},
		Extractors:    []Extractor{LoopHTMLExtractor{}, DOMExtractor{}, NextDataExtractor{}, RegexExtractor{}},
	}
	result := service.ScrapeOnce(context.Background(), site.BaseURL, site)
	if browser.calls != 0 || len(result.Items) != 1 || len(result.Errors) != 0 {
		t.Fatalf("browser calls %d, items %d, errors %v", browser.calls, len(result.Items), result.Errors)
	}
	got := result.Items[0]
	if got.URL != vehicle || got.Title != "Luxury Conversion Van" || got.VIN != "1GBFG154X81127050" ||
		got.StockID != "1127050" || got.Price != "$16,995" || got.Mileage != "96,183 Mi" ||
		got.Year != "2008" || got.Make != "Chevrolet" || got.Model != "1500 Extended Cab" ||
		len(got.Images) != 1 || got.PrimaryImage != "https://cdn.test/van.jpg" {
		t.Fatalf("unexpected vehicle %+v", got)
	}

	site.ListPage.AllowTitleAndURLOnly = false
	if items, _ := (DOMExtractor{}).Extract(context.Background(), listing, site.BaseURL, site); len(items) != 0 {
		t.Fatalf("title-only links must require opt-in, got %v", items)
	}
}
