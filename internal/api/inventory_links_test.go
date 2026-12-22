package api

import (
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/sites"
)

func TestInventoryLinksAllowDirectScraping(t *testing.T) {
	s := Server{cfg: config.Config{CacheOnlyURLs: config.DefaultCacheOnlyURLs}}
	loader := config.NewLoader("../../configs/sites")
	for _, source := range []string{
		"https://www.babbittford.com/inventory/new",
		"https://www.babbittford.com/inventory/used",
		"https://www.bobbycombsrvcenter.com/inventory",
		"https://christensentrucksales.com/inventory/",
		"https://www.dnkselect.com/pre-owned-cars",
		"https://www.gbautosales.com/inventory",
		"https://www.tucsonusedcarsandtrucks.com/pre-owned-cars",
		"https://www.markmillersubarusouthtowne.com/new-inventory",
		"https://www.utahusedcarfactory.com/inventory",
		"https://www.saiautosale.com/cars-for-sale",
		"https://www.saiautosale.com/inventory?clearall=1",
		"https://www.usedvwaudi.com/search-used-cars-near-phoenix",
	} {
		if s.isCacheOnly(source) {
			t.Errorf("%s still cache-only", source)
		}
		if _, err := loader.LoadByName(sites.CacheKeyForSourceURL(source)); err != nil {
			t.Errorf("missing template for %s: %v", source, err)
		}
	}
}
