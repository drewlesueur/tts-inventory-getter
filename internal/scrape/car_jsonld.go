package scrape

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// A marketing title may omit the year or truncate a multi-word model.
// Only replace title-derived guesses with the matching vehicle's own data.
func applyCarJSONLD(item *model.InventoryItem, doc *goquery.Document) {
	vin := validVINCandidate(item.VIN)
	if vin == "" {
		return
	}
	doc.Find(`script[type="application/ld+json"]`).EachWithBreak(func(_ int, script *goquery.Selection) bool {
		var data struct {
			Graph []json.RawMessage `json:"@graph"`
		}
		if json.Unmarshal([]byte(script.Text()), &data) != nil {
			return true
		}
		for _, node := range data.Graph {
			var car struct {
				Type  string `json:"@type"`
				VIN   string `json:"vehicleIdentificationNumber"`
				Year  string `json:"vehicleModelDate"`
				Brand struct{ Name string }
				Model string
				Image []string
			}
			if json.Unmarshal(node, &car) != nil || car.Type != "Car" || !strings.EqualFold(car.VIN, vin) {
				continue
			}
			if car.Year != "" && car.Brand.Name != "" && car.Model != "" {
				item.Year, item.Make, item.Model = car.Year, car.Brand.Name, car.Model
			}
			if len(car.Image) > 0 && slices.Contains(item.Images, car.Image[0]) {
				item.PrimaryImage = car.Image[0]
			}
			return false
		}
		return true
	})
}
