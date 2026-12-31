package sites

import (
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestInventoryAssignmentsResolveToDealerTemplates(t *testing.T) {
	loader := config.NewLoader("../../configs/sites")
	for _, original := range []string{
		"https://choiceautout.com/",
		"https://www.cactusjacksauto.com/locations/mesa/?utm_source=website&utm_medium=gmb",
		"https://www.ultimatepowersportsaz.com/?utm_source=google&utm_campaign=gbp",
		"https://atlantausedcarsinc.com/inventory?clearall=1",
		"https://mountainautoslc.com/inventory",
		"https://www.northshoreag.com/",
		"https://www.northshoreag.com/chattanooga-inventory.aspx",
	} {
		key := CacheKeyForSourceURL(original)
		site, err := loader.LoadByName(key)
		if err != nil || site.Name != key || site.BaseURL != config.InventoryListingURL(original) {
			t.Errorf("wrong template for %s: %s %s %v", original, site.Name, site.BaseURL, err)
		}
	}
	const other = "https://www.cactusjacksauto.com/inventory/?location=cactus-jacks-auto-chandler"
	if CacheKeyForSourceURL(other) == CacheKeyForSourceURL("https://www.cactusjacksauto.com/locations/mesa/") {
		t.Fatal("Mesa template used for Chandler")
	}
	for _, filtered := range []string{
		"https://www.ultimatepowersportsaz.com/?make=toyota",
		"https://www.northshoreag.com/inventory.aspx?_location=13828",
		"https://www.northshoreag.com/nashville-inventory.aspx",
	} {
		if config.InventoryListingURL(filtered) != filtered {
			t.Errorf("overrode explicit inventory search %s", filtered)
		}
	}
}
