package scrape

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

const usedVWAudiSite = "url::www.usedvwaudi.com/search-used-cars-near-phoenix"

type liftKitVehicle struct {
	ID        string `json:"vehicle_id"`
	Site      string `json:"vehicle_site"`
	Photo     string `json:"vehicle_photo"`
	Title     string `json:"vehicle_full_name"`
	Status    string `json:"updated_vehicle_status"`
	Year      string `json:"vehicle_year"`
	Make      string `json:"vehicle_make"`
	Model     string `json:"vehicle_model"`
	VIN       string `json:"vehicle_vin"`
	Stock     string `json:"vehicle_stock"`
	Mileage   string `json:"vehicle_mileage"`
	Price     string `json:"vehicle_final_price"`
	HidePrice string `json:"vehicle_hideprice"`
	Color     string `json:"vehicle_color"`
}

var liftKitSeparator = regexp.MustCompile(`[-/\s]+`)

// LiftKit renders a subset of the inventory at a time. Read the full source
// array without executing any of the dealer's JavaScript.
func extractUsedVWAudi(page string) ([]model.InventoryItem, []model.StructuredError) {
	_, raw, found := strings.Cut(page, "$vehicles = ")
	var vehicles []liftKitVehicle
	if !found || json.NewDecoder(strings.NewReader(raw)).Decode(&vehicles) != nil || len(vehicles) == 0 {
		return nil, []model.StructuredError{{Code: "INVALID_INVENTORY", Message: "Missing or malformed LiftKit inventory"}}
	}
	// Conflicting stock or VIN pairs cannot safely identify a vehicle during import.
	stocks, vins := map[string]int{}, map[string]int{}
	for i := range vehicles {
		v := &vehicles[i]
		v.VIN = validVINCandidate(v.VIN)
		v.Stock = normalizeStockID(v.Stock)
		stocks[strings.ToUpper(v.Stock)]++
		vins[v.VIN]++
	}
	var items []model.InventoryItem
	for _, v := range vehicles {
		if v.ID == "" || v.Title == "" || v.VIN == "" || isMissingStockID(v.Stock) || stocks[strings.ToUpper(v.Stock)] != 1 || vins[v.VIN] != 1 {
			continue
		}
		slug := strings.Join([]string{v.Status, v.Year, v.Make, v.Model}, "-")
		slug = liftKitSeparator.ReplaceAllString(strings.ReplaceAll(slug, "&", ""), "-")
		item := model.InventoryItem{
			Title: v.Title, VIN: v.VIN, StockID: v.Stock,
			Year: v.Year, Make: v.Make, Model: v.Model,
			Color: v.Color, Mileage: v.Mileage,
			URL: "https://www.usedvwaudi.com/inventory/" + url.PathEscape(slug) + "/" + url.PathEscape(v.ID),
		}
		if v.HidePrice == "0" && v.Price != "" && v.Price != "0.00" && v.Price != "0" {
			item.Price = "$" + strings.TrimSuffix(v.Price, ".00")
		}
		if v.Site != "" && v.Photo != "" {
			item.PrimaryImage = fmt.Sprintf("https://liftkit.imgix.net/%s/%s/%s-large.jpg", url.PathEscape(v.Site), url.PathEscape(v.ID), url.PathEscape(v.Photo))
			item.Images = []string{item.PrimaryImage}
		}
		items = append(items, item)
	}
	if skipped := len(vehicles) - len(items); skipped > 0 {
		return items, []model.StructuredError{{Code: "INVALID_ITEMS_FILTERED", Message: fmt.Sprintf("Excluded %d LiftKit listings with missing or conflicting identities", skipped)}}
	}
	return items, nil
}
