package scrape

import (
	"encoding/json"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

const txWorkTrucksSite = "url::txworktrucks.com/all-inventory"

// The stock index contains only links. Use the dealer's separate spec values
// rather than interpreting adjacent labels or marketing copy as vehicle data.
func fillTXWorkTrucksDetails(item *model.InventoryItem, doc *goquery.Document) {
	text := func(selector string) string {
		return clean(doc.Find(selector).First().Text())
	}
	spec := func(name string) string {
		value := text(".txw-vdp__spec--" + name + " .txw-vdp__spec-value")
		if value == "-" {
			return ""
		}
		return value
	}
	if item.Title == "" {
		item.Title = text(".txw-vdp__title")
	}
	if item.Price == "" {
		item.Price = text(".txw-vdp__price-value")
	}
	if item.Mileage == "" {
		item.Mileage = spec("mileage")
	}
	item.Color = spec("exterior")
	item.Engine = spec("engine")
	item.Transmission = spec("transmission")
	item.DriveType = spec("drive")
	item.FuelType = spec("fuel")
	item.Style = spec("trim")
	item.CityMPG = normalizeMPGValue(text(".txw-vdp__mpg-unit:has([data-wb-field=txw_v_mpg_city]) .txw-vdp__mpg-value"))
	item.HighwayMPG = normalizeMPGValue(text(".txw-vdp__mpg-unit:has([data-wb-field=txw_v_mpg_hwy]) .txw-vdp__mpg-value"))

	// The shared image filter collects a set. Prefer the dealer's lead
	// photo when it survived that filter.
	lead := detailImageURL(doc.Find(".txw-vdp__slide img").First())
	for i, image := range item.Images {
		if image == lead {
			item.Images[0], item.Images[i] = image, item.Images[0]
			item.PrimaryImage = image
			break
		}
	}

	// Some titles omit even the year. Only trust a graph entry for this VIN.
	var data struct {
		Graph []struct {
			VIN string `json:"vehicleIdentificationNumber"`
			Year string `json:"vehicleModelDate"`
			Brand struct{ Name string }
			Model string
			BodyType string
		} `json:"@graph"`
	}
	if json.Unmarshal([]byte(doc.Find(`script[type="application/ld+json"]`).First().Text()), &data) != nil {
		return
	}
	for _, car := range data.Graph {
		if car.VIN != "" && strings.EqualFold(car.VIN, clean(item.VIN)) {
			item.Year, item.Make, item.Model = car.Year, car.Brand.Name, car.Model
			// The dealer sometimes labels an Express conversion as a pickup
			// cab. Use the explicit Chevrolet van trim in that conflict.
			if strings.EqualFold(item.Make, "Chevrolet") && strings.HasSuffix(strings.ToLower(item.Model), " extended cab") &&
				strings.HasPrefix(strings.ToLower(item.Style), "express ") && strings.Contains(strings.ToLower(item.Style), "van") {
				item.Make, item.Model = "Chevrolet", "Express"
			}
			item.BodyType = car.BodyType
			return
		}
	}
}
