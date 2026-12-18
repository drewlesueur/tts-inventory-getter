package scrape

import (
	"context"
	"encoding/xml"
	"fmt"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

const goliathSite = "url::www.tucsonusedcarsandtrucks.com/pre-owned-cars"

var goliathVehicleURL = regexp.MustCompile(`^https://www\.tucsonusedcarsandtrucks\.com/inventory/[a-zA-Z0-9-]+-([0-9]+)$`)

// Dealr's public page links return page one even for ?page=2. Use the
// dealer's vehicle sitemap only when it agrees with the live inventory.
func goliathListings(ctx context.Context, f Fetcher, listing string) ([]model.InventoryItem, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(listing))
	if err != nil {
		return nil, err
	}
	var count int
	if _, err := fmt.Sscanf(clean(doc.Find(`[data-slot="srp-results-count"]`).First().Text()), "%d", &count); err != nil || count <= 0 || f == nil {
		return nil, fmt.Errorf("missing Goliath inventory count or fetcher")
	}
	data, err := f.Fetch(ctx, "https://www.tucsonusedcarsandtrucks.com/sitemap/inventory-0.xml")
	if err != nil {
		return nil, err
	}
	var index struct {
		Links []string `xml:"url>loc"`
	}
	if err := xml.Unmarshal([]byte(data), &index); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var items []model.InventoryItem
	for _, link := range index.Links {
		match := goliathVehicleURL.FindStringSubmatch(link)
		if match == nil || seen[match[1]] {
			return nil, fmt.Errorf("invalid or duplicate Goliath vehicle link")
		}
		seen[match[1]] = true
		items = append(items, model.InventoryItem{URL: link})
	}
	if len(items) != count {
		return nil, fmt.Errorf("Goliath lists %d vehicles but sitemap contains %d", count, len(items))
	}
	// A stale sitemap can have the right count after a vehicle is replaced.
	cards := doc.Find("article[data-dealr-vehicle-id]")
	if cards.Length() == 0 {
		return nil, fmt.Errorf("missing Goliath listing cards")
	}
	for i := 0; i < cards.Length(); i++ {
		id := cards.Eq(i).AttrOr("data-dealr-vehicle-id", "")
		if !seen[id] {
			return nil, fmt.Errorf("Goliath sitemap missing listed vehicle %q", id)
		}
	}
	return items, nil
}

func fillGoliathDetails(item *model.InventoryItem, doc *goquery.Document) {
	text := func(selector string) string { return clean(doc.Find(selector).First().Text()) }
	item.Title = text("h1[data-slot=vdp-vehicle-name]")
	item.Price = text("[data-dealr-vdp-price]")
	item.Mileage = text("tr[data-field=mileage] td")
	item.PrimaryImage = firstAttr(doc.Selection, "meta[property='og:image']", "content")
	if item.PrimaryImage != "" {
		item.Images = []string{item.PrimaryImage}
	}
}

// Never publish a partial set of sitemap links as a complete inventory.
func validateGoliathInventory(items []model.InventoryItem, expected int) error {
	if len(items) != expected {
		return fmt.Errorf("Goliath returned %d of %d vehicles", len(items), expected)
	}
	stocks, vins := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		stock := strings.ToUpper(item.StockID)
		vin := validVINCandidate(item.VIN)
		if item.Title == "" || vin == "" || isMissingStockID(stock) || stock == vin || stocks[stock] || vins[vin] {
			return fmt.Errorf("missing or conflicting Goliath vehicle identity at %s", item.URL)
		}
		stocks[stock], vins[vin] = true, true
	}
	return nil
}
