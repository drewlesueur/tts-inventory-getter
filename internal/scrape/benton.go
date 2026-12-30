package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

type bentonVehicle struct {
	VIN, Make, Model string
	Year int `json:"make_year"`
	Trim string `json:"car_trim"`
	Stock string `json:"stock_number"`
	Color string `json:"exterior_color"`
	Condition string `json:"car_condition"`
	Dealers []int `json:"dealer_ids"`
	Photos []string `json:"webp_images"`
	Price json.RawMessage
	Odometer json.Number
}

var bentonVIN = regexp.MustCompile(`^[A-HJ-NPR-Z0-9]{17}$`)
var listingStockKey = regexp.MustCompile(`[^A-Z0-9]`)
var bentonSlugChar = regexp.MustCompile(`[^a-zA-Z0-9-]`)

// Motive's public search scopes shared vehicles by dealer_ids, not the owning
// dealer_id. HTML pagination can return an HTTP 200 challenge after a few pages.
func scrapeBentonNew(ctx context.Context, sourceURL string, site config.SiteConfig, opts Options) RunResult {
	fail := func(err error) RunResult {
		return RunResult{Errors: []model.StructuredError{{Code: "BENTON_INVENTORY_FAILED", Message: err.Error()}}}
	}
	if !config.IsBentonNewInventoryURL(sourceURL) {
		return fail(fmt.Errorf("expected the unfiltered Benton Nissan new inventory URL"))
	}
	const endpoint = "https://g58lko3etj-dsn.algolia.net/1/indexes/production-inventory-global_price_asc/query"
	const query = `{
		"filters":"is_active:true AND dealer_ids:\"3433\" AND car_condition:\"New\"",
		"hitsPerPage":1000,
		"attributesToRetrieve":"vin,stock_number,make_year,make,model,car_trim,price,webp_images,odometer,car_condition,exterior_color,dealer_ids"
	}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(query))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Algolia-Application-Id", "G58LKO3ETJ")
	req.Header.Set("X-Algolia-API-Key", site.MotiveSearchKey)
	req.Header.Set("Referer", "https://bentonnissan.com/")
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := diagnosticHTTPDo(client, req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("Motive search returned HTTP %d", resp.StatusCode))
	}
	var result struct {
		Total int `json:"nbHits"`
		Pages int `json:"nbPages"`
		Page *int
		Exact bool `json:"exhaustiveNbHits"`
		Hits []bentonVehicle
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result); err != nil {
		return fail(err)
	}
	// A capped search must never become a complete scheduled snapshot.
	if !result.Exact || result.Page == nil || *result.Page != 0 || result.Pages != 1 || result.Total == 0 || result.Total != len(result.Hits) {
		return fail(fmt.Errorf("incomplete Motive inventory: %d of %d vehicles, pages=%d, exact=%t",
			len(result.Hits), result.Total, result.Pages, result.Exact))
	}
	items := make([]model.InventoryItem, 0, result.Total)
	seen := make(map[string]bool, result.Total)
	stocks := make(map[string]bool, result.Total)
	for i, v := range result.Hits {
		if v.Condition != "New" || !slices.Contains(v.Dealers, 3433) ||
			!bentonVIN.MatchString(v.VIN) || validVINCandidate(v.VIN) == "" || seen[v.VIN] {
			return fail(fmt.Errorf("unexpected or duplicate vehicle at result %d", i+1))
		}
		seen[v.VIN] = true
		if v.Year <= 0 || strings.TrimSpace(v.Make) == "" || strings.TrimSpace(v.Model) == "" {
			return fail(fmt.Errorf("missing vehicle description at result %d", i+1))
		}
		item := model.InventoryItem{
			VIN: v.VIN, StockID: v.Stock, Year: strconv.Itoa(v.Year), Make: v.Make, Model: v.Model,
			Style: v.Trim, Color: v.Color, Mileage: v.Odometer.String(),
		}
		parts := []string{item.Year, v.Make, v.Model}
		if v.Trim != "" {
			parts = append(parts, v.Trim)
		}
		item.Title = strings.Join(parts, " ")
		slug := bentonSlugChar.ReplaceAllString("New-"+strings.Join(parts, "-")+"-"+v.VIN, "_")
		item.URL = "https://bentonnissan.com/inventory/" + slug
		// Zero and blank prices mean no published sale price, not MSRP.
		var price json.Number
		if json.Unmarshal(v.Price, &price) == nil {
			if amount, err := price.Float64(); err == nil && amount > 0 {
				item.Price = price.String()
			}
		}
		if strings.EqualFold(strings.TrimSpace(item.StockID), "null") {
			item.StockID = ""
		}
		item = NormalizeItem(sourceURL, item)
		// TapToSign matches on stock without punctuation. Include VIN fallbacks
		// in the same check so two listings cannot overwrite one another.
		stock := listingStockKey.ReplaceAllString(item.StockID, "")
		if stock == "" || stocks[stock] {
			return fail(fmt.Errorf("unusable or conflicting stock at result %d", i+1))
		}
		stocks[stock] = true
		// Motive's ordered gallery uses extensionless asset keys.
		for _, key := range v.Photos {
			if key := strings.TrimSpace(key); key != "" {
				item.Images = append(item.Images, "https://images.app.ridemotive.com/"+url.PathEscape(key))
			}
		}
		if len(item.Images) > 0 {
			item.PrimaryImage = item.Images[0]
		}
		items = append(items, applyItemAliases(item, opts.DealershipID, sourceURL))
	}
	items = limitIndexItems(items, site.ListPage.MaxItems)
	reportItemsProgress(opts, "items_extracted", items)
	return RunResult{Items: items, AdvertisedTotal: result.Total}
}
