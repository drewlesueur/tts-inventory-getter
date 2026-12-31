package scrape

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

var gridSummary = regexp.MustCompile(`(?i)Page:\s*(\d+)\s+of\s+(\d+)\s*\(([\d,]+)\s+vehicles?\)`)

// Check each page independently. A successful GET can repeat page one or
// return a different listing set while the site is being updated.
func gridIdentities(pages []scrapedPageHTML, site config.SiteConfig) (map[string]string, error) {
	identities := make(map[string]string)
	stocks := make(map[string]bool)
	total := 0
	for i, page := range pages {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page.html))
		if err != nil {
			return nil, err
		}
		m := gridSummary.FindStringSubmatch(doc.Find(site.ListPage.TotalSelector).First().Text())
		if m == nil || parsePositiveInt(m[1]) != i+1 || parsePositiveInt(m[2]) != len(pages) {
			return nil, fmt.Errorf("missing or unexpected DealerCarSearch page %d of %d", i+1, len(pages))
		}
		n := parsePositiveInt(strings.ReplaceAll(m[3], ",", ""))
		if n <= 0 || (i > 0 && n != total) {
			return nil, fmt.Errorf("inconsistent DealerCarSearch total on page %d", i+1)
		}
		total = n
		cards := doc.Find(site.ListPage.CardSelector)
		before := len(identities)
		cards.Each(func(_ int, card *goquery.Selection) {
			vin := findVINInText(card.Find(site.ListPage.VINSelector).First().Text())
			stock := normalizeStockID(card.Find(site.ListPage.StockSelector).First().Text())
			key := listingStockKey.ReplaceAllString(strings.ToUpper(stock), "")
			if validVINCandidate(vin) == "" || key == "" || stocks[key] {
				return
			}
			stocks[key] = true
			identities[vin] = stock
		})
		if cards.Length() == 0 || len(identities)-before != cards.Length() {
			return nil, fmt.Errorf("missing or duplicate DealerCarSearch identity on page %d", i+1)
		}
	}
	if total == 0 || len(identities) != total {
		return nil, fmt.Errorf("received %d of %d DealerCarSearch listings", len(identities), total)
	}
	return identities, nil
}

func matchesGrid(items []model.InventoryItem, expected map[string]string) bool {
	if len(items) != len(expected) {
		return false
	}
	for _, item := range items {
		if stock, ok := expected[item.VIN]; !ok || stock != item.StockID {
			return false
		}
		delete(expected, item.VIN)
	}
	return true
}
