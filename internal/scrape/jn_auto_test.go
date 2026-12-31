package scrape

import (
	"context"
	"testing"
	"strings"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestJNAutoInventory(t *testing.T) {
	site, err := config.NewLoader("../../configs/sites").LoadByName("url::www.jnautosales.com/used-vehicles-huntington-ut")
	if err != nil {
		t.Fatal(err)
	}
	const base = "https://www.jnautosales.com/used-vehicles-huntington-ut"
	const kia = "/vehicle-details/used-2025-kia-telluride-sx-prestige-huntington-ut-id-67024690"
	const camry = "/vehicle-details/used-2025-toyota-camry-hybrid-se-price-ut-id-66915891"
	card := func(path, title, mileage, price string) string {
		return `<div class="vehicle-item inventory-listing__item js-vehicle-item">
			<a class="js-vehicle-item-link" href="` + path + `"><h6 class="js-vehicle-item-title">` + title + `</h6>
			<span class="vehicle-highlights__additional-label">Mileage</span>
			<span class="vehicle-highlights__additional-value">` + mileage + `</span></a>
			<div class="price __final-price"><div class="price_value">` + price + `</div></div></div>`
	}
	detail := func(stock, vin string) string {
		return `<table class="fields"><tr><td class="name">Date in Stock</td><td class="value">12/01/2026</td></tr>
			<tr><td class="name"><div>Stock</div></td><td class="value">` + stock + `</td></tr>
			<tr><td class="name"><div>VIN</div></td><td class="value">` + vin + `</td></tr></table>`
	}
	fetcher := pageFetcher{pages: map[string]string{
		base: `<div class="inventory-heading__count">2 Results</div><link rel="next" href="/used-vehicles-huntington-ut?limit=20&offset=20"><li>Filters</li>` +
			card(kia, "2025 Kia Telluride SX-Prestige", "28,038", "Call For Price"),
		base + "?limit=20&offset=20": card(camry, "2025 Toyota Camry Hybrid SE", "39,780", "$27,995"),
		"https://www.jnautosales.com" + kia: detail("8598", "5XYP5DGC1SG593923"),
		"https://www.jnautosales.com" + camry: detail("8551", "4T1DAACK0SU133365"),
	}}
	svc := Service{
		Fetcher: fetcher,
		DetailFetcher: HTMLDetailFetcher{Fetcher: fetcher},
		Extractors: []Extractor{LoopHTMLExtractor{}, DOMExtractor{}, NextDataExtractor{}, RegexExtractor{}},
		Concurrency: 1,
	}
	result := svc.ScrapeOnce(context.Background(), base, site)
	if len(result.Errors) != 0 || len(result.Items) != 2 {
		t.Fatalf("got %d vehicles, errors %v", len(result.Items), result.Errors)
	}
	for i, item := range result.Items {
		if item.VIN != []string{"5XYP5DGC1SG593923", "4T1DAACK0SU133365"}[i] ||
			item.StockID != []string{"8598", "8551"}[i] ||
			item.Price != []string{"Call For Price", "$27,995"}[i] ||
			item.Mileage != []string{"28,038", "39,780"}[i] {
			t.Errorf("vehicle %d: %+v", i, item)
		}
	}

	// A stale count must not truncate a larger listing into an apparently complete pull.
	original := fetcher.pages[base]
	fetcher.pages[base] = strings.Replace(original, "2 Results", "1 Result", 1)
	if r := svc.ScrapeOnce(context.Background(), base, site); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Error("accepted more listing cards than the advertised count")
	}
	fetcher.pages[base] = original
	second := base + "?limit=20&offset=20"
	fetcher.pages[second] = `<div class="inventory-heading__count">3 Results</div>` + fetcher.pages[second]
	if r := svc.ScrapeOnce(context.Background(), base, site); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Error("accepted inconsistent counts across pages")
	}
	fetcher.pages[second] = card(camry, "2025 Toyota Camry Hybrid SE", "39,780", "$27,995")

	// A stock date cannot substitute for an absent Stock cell.
	fetcher.pages["https://www.jnautosales.com"+camry] = detail("", "4T1DAACK0SU133365")
	if r := svc.ScrapeOnce(context.Background(), base, site); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Fatal("missing stock allowed a partial import")
	}
	delete(fetcher.pages, base+"?limit=20&offset=20")
	if r := svc.ScrapeOnce(context.Background(), base, site); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Fatal("truncated listing allowed a partial import")
	}
}
