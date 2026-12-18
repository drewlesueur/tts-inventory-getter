package scrape

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

const mountainAutoSite = "url::mountainautoslc.com/inventory"

// The dealer bootstraps Angular with the complete inventory. Its rendered
// cards may be absent on an HTTP fetch or truncated by client-side filters.
func mountainAutoListings(page string) ([]model.InventoryItem, error) {
	_, script, ok := strings.Cut(page, `factory("BootstrapService"`)
	if !ok {
		return nil, fmt.Errorf("Mountain Auto bootstrap missing")
	}
	raw, _, _ := strings.Cut(script, "</script>")
	_, raw, ok = strings.Cut(raw, "vehicles:")
	if !ok {
		return nil, fmt.Errorf("Mountain Auto vehicles missing")
	}
	var rows []struct {
		ListingID, Year             int
		Make, Model, Trim           string
		VIN, StockNumber            string
		ExteriorColor, BodyStyle    string
		MediumPhotoURL, PhotoURL    string
		Transmission, Engine, Drive string
		Mileage                     json.Number
		NotForSale                  bool
		PriceSlots                  []struct {
			SlotType, Value string
			StrikeThrough   bool
		}
	}
	if err := json.NewDecoder(strings.NewReader(raw)).Decode(&rows); err != nil {
		return nil, fmt.Errorf("Mountain Auto inventory: %w", err)
	}
	slug := strings.NewReplacer("&", "AND", " ", "-", ".", "")
	var items []model.InventoryItem
	for _, r := range rows {
		if r.NotForSale {
			continue
		}
		if r.ListingID <= 0 || validVINCandidate(r.VIN) == "" || r.Make == "" || r.Model == "" || r.Year == 0 {
			return nil, fmt.Errorf("invalid Mountain Auto listing %d", r.ListingID)
		}
		year := strconv.Itoa(r.Year)
		item := model.InventoryItem{
			Title: clean(strings.Join([]string{year, r.Make, r.Model, r.Trim}, " ")),
			Year:  year, Make: r.Make, Model: r.Model, Style: r.Trim,
			VIN: r.VIN, StockID: r.StockNumber, Mileage: r.Mileage.String(),
			Color: r.ExteriorColor, BodyType: r.BodyStyle, DriveType: r.Drive,
			Engine: r.Engine, Transmission: r.Transmission,
			URL:          fmt.Sprintf("https://mountainautoslc.com/%d/%s", r.ListingID, url.PathEscape(slug.Replace(year+" "+r.Make+" "+r.Model))),
			PrimaryImage: r.MediumPhotoURL,
		}
		if item.PrimaryImage == "" {
			item.PrimaryImage = r.PhotoURL
		}
		if item.PrimaryImage != "" {
			item.Images = []string{item.PrimaryImage}
		}
		for _, slot := range r.PriceSlots {
			if slot.SlotType == "default" && !slot.StrikeThrough {
				item.Price = slot.Value
				break
			}
		}
		items = append(items, item)
	}
	return items, nil
}
