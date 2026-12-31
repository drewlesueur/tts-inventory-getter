package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// Each public page carries a Vehicle ItemList and the search state used to
// render it. Match both by VIN and stock. Offer.price can include conditional
// incentives, so use the displayed functional price, leaving inquiries blank.
var rideMotivePaging = regexp.MustCompile(`"totalHits":([0-9]+),"pageCount":([0-9]+),"firstPage":([0-9]+),"loadedThroughPage":([0-9]+)`)

// RideMotive embeds the page boundaries and vehicles in Next.js response chunks.
func rideMotivePage[T any](doc *goquery.Document, page int) ([]T, int, int, error) {
	var state strings.Builder
	for _, script := range doc.Find("script").EachIter() {
		raw, ok := strings.CutPrefix(script.Text(), "self.__next_f.push([1,")
		var chunk string
		if ok && json.NewDecoder(strings.NewReader(raw)).Decode(&chunk) == nil {
			state.WriteString(chunk)
		}
	}
	m := rideMotivePaging.FindStringSubmatch(state.String())
	if m == nil || parsePositiveInt(m[3]) != page || parsePositiveInt(m[4]) != page {
		return nil, 0, 0, fmt.Errorf("missing RideMotive inventory pagination on page %d", page)
	}
	total, pages := parsePositiveInt(m[1]), parsePositiveInt(m[2])
	if pages < 1 || pages > 100 || total < pages || pages < page {
		return nil, 0, 0, fmt.Errorf("invalid RideMotive inventory totals")
	}
	var rows []T
	_, raw, ok := strings.Cut(state.String(), `"vehicles":`)
	if !ok || json.NewDecoder(strings.NewReader(raw)).Decode(&rows) != nil || len(rows) == 0 {
		return nil, 0, 0, fmt.Errorf("missing RideMotive search results on page %d", page)
	}
	return rows, total, pages, nil
}

func (s Service) redRockPages(ctx context.Context, source string, opts Options) ([]model.InventoryItem, error) {
	fetcher := s.directListingService("redrocknissan").Fetcher
	var items []model.InventoryItem
	vins, stocks := map[string]bool{}, map[string]bool{}
	total, pages := 0, 1
	for page := 1; page <= pages; page++ {
		u := source
		if page > 1 {
			u += fmt.Sprintf("?page=%d", page)
		}
		html, err := fetcher.Fetch(ctx, u)
		if err != nil {
			return nil, err
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
		if err != nil {
			return nil, err
		}
		type vehicle struct {
			VIN string
			Stock string `json:"stock_number"`
			Price int `json:"functional_price"`
		}
		rows, hits, count, err := rideMotivePage[vehicle](doc, page)
		if err != nil {
			return nil, err
		}
		if page == 1 {
			total, pages = hits, count
		} else if total != hits || pages != count {
			return nil, fmt.Errorf("inconsistent Red Rock inventory totals")
		}
		type vehicleList struct {
			Type string `json:"@type"`
			Entries []struct {
				Item struct {
					Type string `json:"@type"`
					VIN string `json:"vehicleIdentificationNumber"`
					Name, SKU, Image, ItemCondition string
					Offers struct{ URL string }
				}
			} `json:"itemListElement"`
		}
		var list vehicleList
		for _, script := range doc.Find(`script[type="application/ld+json"]`).EachIter() {
			var candidate vehicleList
			if json.Unmarshal([]byte(script.Text()), &candidate) == nil && candidate.Type == "ItemList" {
				list = candidate
				break
			}
		}
		if list.Type != "ItemList" || len(list.Entries) != len(rows) {
			return nil, fmt.Errorf("incomplete Red Rock inventory list on page %d", page)
		}
		for i, row := range rows {
			v := list.Entries[i].Item
			stock := normalizeStockID(row.Stock)
			vin := exactListingVIN(row.VIN)
			if v.Type != "Vehicle" || v.ItemCondition != "NewCondition" || clean(v.Name) == "" ||
				vin == "" || vin != v.VIN || vins[vin] || plausibleStockID(stock) == "" || stock != v.SKU || stocks[stock] ||
				!strings.HasPrefix(v.Offers.URL, "https://redrocknissan.com/inventory/New-") || !strings.HasSuffix(v.Offers.URL, "-"+vin) {
				return nil, fmt.Errorf("invalid or duplicate Red Rock vehicle on page %d, row %d", page, i+1)
			}
			vins[vin], stocks[stock] = true, true
			item := model.InventoryItem{VIN: vin, StockID: stock, URL: v.Offers.URL, Title: strings.ReplaceAll(v.Name, "®", "")}
			if row.Price > 0 {
				item.Price = fmt.Sprint(row.Price)
			}
			if strings.HasPrefix(v.Image, "https://images.app.ridemotive.com/") {
				item.PrimaryImage, item.Images = v.Image, []string{v.Image}
			}
			items = append(items, applyItemAliases(NormalizeItem(source, item), opts.DealershipID, source))
		}
		RecordDiagnostic(ctx, model.DiagnosticEvent{Stage: "pagination", URL: u, Count: len(items)})
	}
	if len(items) != total {
		return nil, fmt.Errorf("expected %d Red Rock vehicles, received %d", total, len(items))
	}
	return items, nil
}
