package scrape

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestRedRockNewInventory(t *testing.T) {
	const source = "https://redrocknissan.com/cars/new-vehicles"
	const card = `<div aria-label="Listing for 2026 Altima, stock number 260221">
		<a href="/inventory/New-Altima-1N4BL4DV2TN367802"><img alt="Image 0"></a>
		<a href="/inventory/New-Altima-1N4BL4DV2TN367802"><h2>2026 Nissan® Altima 2.5 SV</h2></a>
		<ul><li data-pricing-element-id="1"><span>MSRP</span><span>$31,130</span></li>
		<li data-pricing-element-id="2"><span>Dealer Handling Fee</span><span>+$579</span></li>
		<li data-pricing-element-id="3"><span>Price</span><span>$30,959</span></li></ul>
	</div>`
	browser := &staticBrowser{html: card}
	service := Service{AltBrowser: browser}
	run := func() RunResult {
		return service.ScrapeOnceWithOptions(context.Background(), source, config.SiteConfig{}, Options{DealershipID: "dealer"})
	}
	result := run()
	if len(result.Errors) != 0 || len(result.Items) != 1 {
		t.Fatalf("unexpected inventory: %+v", result)
	}
	item := result.Items[0]
	if item.StockID != "260221" || item.VIN != "1N4BL4DV2TN367802" || item.Make != "Nissan" ||
		item.Price != "30959" || item.VehicleListPrice != item.Price || item.Website != source {
		t.Fatalf("unexpected vehicle: %+v", item)
	}
	for _, invalid := range []string{card, strings.ReplaceAll(card, "1N4BL4DV2TN367802", "invalid")} {
		browser.html = card + invalid
		if got := run(); len(got.Items) != 0 || len(got.Errors) == 0 {
			t.Fatal("returned partial inventory")
		}
	}
	if config.IsRedRockNewInventory(source+"?model=Altima") || config.IsRedRockNewInventory("https://example.com/cars/new-vehicles") {
		t.Fatal("matched another inventory source")
	}
}

func TestRedRockCollectsRemovedPages(t *testing.T) {
	path := os.Getenv("CHROME_BIN")
	if path == "" {
		t.Skip("set CHROME_BIN for the browser fixture")
	}
	alloc, stop := chromedp.NewExecAllocator(context.Background(), append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(path))...)
	defer stop()
	tab, closeTab := chromedp.NewContext(alloc)
	defer closeTab()
	ctx, cancel := context.WithTimeout(tab, 15*time.Second)
	defer cancel()
	// Simulate the page replacing its first batch as the user scrolls.
	var result string
	err := chromedp.Run(ctx, chromedp.Navigate("about:blank"), chromedp.Evaluate(`(() => {
		const collect = `+redRockCards+`;
		const show = (stock, end) => {
			document.body.innerHTML = '<div id="inventory-results"><section aria-label="Inventory List">' +
				'<div aria-label="Listing for stock number ' + stock + '"><a href="/inventory/New-' + stock +
				'"></a><ul><li data-pricing-element-id="1">Price</li></ul></div><footer></footer></section></div>';
			if (end) document.querySelector('footer').textContent = "You've reached the end.";
		};
		show("first", false);
		if (collect()) return "premature completion";
		show("last", true);
		return collect();
	})()`, &result))
	if err != nil || !strings.Contains(result, "/inventory/New-first") || !strings.Contains(result, "/inventory/New-last") {
		t.Fatalf("incomplete inventory across page replacement: %q, %v", result, err)
	}
}
