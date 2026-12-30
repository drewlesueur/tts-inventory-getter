package scrape

import (
	"context"
	"fmt"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// Red Rock unmounts cards outside the viewport. Keep a copy of each rendered
// listing and advance to the first missing one until the end marker appears.
const redRockCards = `() => {
	const list = document.querySelector('#inventory-results [aria-label="Inventory List"]');
	if (!list) return false;
	const rows = [...list.querySelectorAll('[aria-label^="Listing for "]')];
	if (!rows.length) return false;
	// Older rows may leave the DOM when another page loads. Reserve each
	// position on first sight so an unloaded row cannot silently disappear.
	const cards = document.redRockCards ||= new Map();
	const labels = new Set();
	for (const row of rows) {
		const label = row.getAttribute("aria-label");
		if (labels.has(label)) return false;
		labels.add(label);
		if (!cards.has(label)) cards.set(label, null);
		if (row.querySelector('a[href^="/inventory/New-"]') && row.querySelector('li[data-pricing-element-id]')) {
			cards.set(label, row.outerHTML);
		}
	}
	const missing = rows.find(row => !cards.get(row.getAttribute("aria-label")));
	if (missing || !list.textContent.includes("You've reached the end.")) {
		(missing || list.lastElementChild).scrollIntoView({block: "center", behavior: "instant"});
		return false;
	}
	const collected = [...cards.values()];
	return !collected.includes(null) && collected.join("");
}`

func (s Service) redRockInventory(ctx context.Context, source string, site config.SiteConfig, opts Options) ([]model.InventoryItem, error) {
	if s.Fetcher != nil {
		return s.redRockPages(ctx, source, opts)
	}
	browser := s.AltBrowser // Chrome in the server, primary browser in the CLI.
	if browser == nil {
		browser = s.Browser
	}
	if browser == nil {
		return nil, fmt.Errorf("Red Rock inventory requires Chrome")
	}
	html, err := browser.Render(ctx, source, site)
	if err != nil {
		return nil, err
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	rows := doc.Find(`[aria-label^="Listing for "]`)
	var items []model.InventoryItem
	seen, stocks := map[string]bool{}, map[string]bool{}
	for _, row := range rows.EachIter() {
		label, _ := row.Attr("aria-label")
		_, stock, _ := strings.Cut(label, "stock number ")
		stock = normalizeStockID(stock)
		link := row.Find(`a[href^="/inventory/New-"]`).Has("h2").First()
		path, _ := link.Attr("href")
		vin := exactListingVIN(path[strings.LastIndex(path, "-")+1:])
		title := clean(strings.ReplaceAll(link.Find("h2").First().Text(), "®", ""))
		price := row.Find(`li[data-pricing-element-id]`).FilterFunction(func(_ int, line *goquery.Selection) bool {
			return clean(line.Find("span").First().Text()) == "Price"
		}).First().Find("span").Last().Text()
		amount := priceAmountRe.FindStringSubmatch(price)
		if vin == "" || seen[vin] || stocks[stock] || plausibleStockID(stock) == "" || title == "" || amount == nil {
			return nil, fmt.Errorf("incomplete or duplicate Red Rock listing for stock %s", stock)
		}
		seen[vin], stocks[stock] = true, true
		item := NormalizeItem(source, model.InventoryItem{
			URL: path, StockID: stock, VIN: vin, Title: title,
			Price: strings.ReplaceAll(amount[1], ",", ""),
		})
		// The carousel also contains a dealer placeholder. Use only actual slides.
		photo := row.Find(`[data-testid="vehicle-carousel"] img[alt="Image 0"]`).First().AttrOr("src", "")
		if strings.HasPrefix(photo, "https://images.app.ridemotive.com/") {
			item.PrimaryImage, item.Images = photo, []string{photo}
		}
		items = append(items, applyItemAliases(item, opts.DealershipID, source))
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("no Red Rock inventory cards found")
	}
	RecordDiagnostic(ctx, model.DiagnosticEvent{Stage: "pagination", URL: source, Count: len(items)})
	return items, nil
}
