package scrape

import (
	"context"
	"fmt"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestBabbittInventory(t *testing.T) {
	loader := config.NewLoader("../../configs/sites")
	for _, section := range []string{"new", "used"} {
		t.Run(section, func(t *testing.T) {
			path := "www.babbittford.com/inventory/" + section
			site, err := loader.LoadByName("url::" + path)
			if err != nil {
				t.Fatal(err)
			}
			const card = `<div class="clean-design-srp-card">
				<a class="srp-vehicle-box" href="/viewdetails/%s/%s/ford-escape">
					<h2 class="vehiclebox-title-main">2024 Ford Escape</h2>
					<img class="srp-vehiclebox-image" src="/images/escape.jpg">
					<div id="copy_vin">%s</div><div id="copy_stock">%s</div>
					<div id="escape-your-price">$22,500</div>
					<div class="details-item-label">Mileage</div><div class="details-item-value">12,345 Miles</div>
				</a></div>`
			page := func(vin, stock string) string {
				return fmt.Sprintf(card, section, vin, vin, stock)
			}
			source := "https://" + path
			pages := pageFetcher{pages: map[string]string{
				source: `<div class="vehicle_results_label">Results: 2 Vehicles</div>` +
					page("3FMCR9BN1TRE32256", "301741") +
					`<a class="page-link" href="?paymenttype=cash&amp;page=2">2</a>`,
				source + "?paymenttype=cash&page=2": page("3FMCR9BN2TRE33304", "301731"),
			}}
			svc := Service{Fetcher: pages, Extractors: []Extractor{DOMExtractor{}}}
			result := svc.ScrapeOnce(context.Background(), source, site)
			if result.AdvertisedTotal != 2 || len(result.Items) != 2 || len(result.Errors) != 0 {
				t.Fatalf("unexpected inventory: %+v", result)
			}
			second := result.Items[1]
			if second.StockID != "301731" || second.VIN != "3FMCR9BN2TRE33304" ||
				second.Title != "2024 Ford Escape" || second.Price != "$22,500" ||
				second.Mileage != "12,345 Miles" || second.PrimaryImage == "" || second.URL == "" {
				t.Fatalf("unexpected vehicle: %+v", second)
			}
		})
	}
}
