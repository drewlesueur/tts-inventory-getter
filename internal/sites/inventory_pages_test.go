package sites

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
)

type listingPages map[string]string

func (pages listingPages) Fetch(_ context.Context, u string) (string, error) {
	if html, ok := pages[u]; ok {
		return html, nil
	}
	return "", fmt.Errorf("missing page %s", u)
}

func TestCompleteDealerListings(t *testing.T) {
	crs := func(page int, stock, vin string) string {
		return fmt.Sprintf(`<li><a href="/finance">Finance</a></li>
		<span class="pager-summary">Page: %d of 2 (2 vehicles)</span>
		<div class="i08r-invBox"><h4 class="i08r_vehicleTitle"><a href="/vdp/%s/car">1973 Ford F350</a></h4>
		<p class="i08r_optStock">Stock #: %s</p><p class="i08r_optVin">VIN:&nbsp;%s</p></div>`, page, stock, stock, vin)
	}
	rock := func(page int, stock, vin string) string {
		state := fmt.Sprintf(`{"vehicles":[{"vin":"%s","stock_number":"%s","functional_price":30959}],"totalHits":2,"pageCount":2,"firstPage":%d,"loadedThroughPage":%d}`, vin, stock, page, page)
		return fmt.Sprintf(`<li>Finance</li><script>self.__next_f.push([1,%s])</script>
		<script type="application/ld+json">{"@type":"ItemList","itemListElement":[{"item":{"@type":"Vehicle","itemCondition":"NewCondition","name":"2026 Nissan Altima","sku":"%s","vehicleIdentificationNumber":"%s","offers":{"price":30459,"url":"https://redrocknissan.com/inventory/New-Altima-%s"}}}]}</script>`, strconv.Quote(state), stock, vin, vin)
	}
	for _, tc := range []struct {
		source, first, last, vin string
	}{
		{"https://crsamerica.com/inventory", crs(1,"12008","F35HRR87153"), crs(2,"11556","159485480"), "159485480"},
		{"https://redrocknissan.com/cars/new-vehicles", rock(1,"260221","1N4BL4DV2TN367802"), rock(2,"270055","JN1BZ4BH8VM552194"), "JN1BZ4BH8VM552194"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			loader := config.NewLoader(t.TempDir())
			loader.Cache(CacheKeyForSourceURL(tc.source), config.SiteConfig{ListPage: config.ListPageConfig{CardSelector: "li"}})
			site, err := (Resolver{Loader: loader}).Resolve(context.Background(), "fixture", tc.source)
			if err != nil || !site.RequiresLiveInventory() {
				t.Fatalf("stale discovery template selected: %v", err)
			}
			next := tc.source + "?page=2"
			pages := listingPages{tc.source: tc.first, next: tc.last}
			service := scrape.Service{Fetcher: pages}
			run := func() scrape.RunResult { return service.ScrapeOnce(context.Background(), tc.source, site) }
			got := run()
			if len(got.Errors) != 0 || got.AdvertisedTotal != 2 || len(got.Items) != 2 || got.Items[1].VIN != tc.vin {
				t.Fatalf("unexpected inventory: %+v", got)
			}
			if config.IsRedRockNewInventory(tc.source) && got.Items[0].Price != "30959" {
				t.Fatal("conditional offer used instead of displayed price")
			}
			site.ListPage.MaxItems = 1
			if preview := run(); len(preview.Items) != 1 || preview.AdvertisedTotal != 2 || len(preview.Errors) != 0 {
				t.Fatal("explicit preview limit did not preserve the source total")
			}
			delete(pages, next)
			if partial := run(); len(partial.Items) != 0 || len(partial.Errors) == 0 {
				t.Fatal("preview limit concealed a missing page")
			}
			site.ListPage.MaxItems = 0
			badPages := []string{tc.first, strings.Replace(tc.last, tc.vin, "", 1), "<li>Finance</li>"}
			if site.Name == config.CRSSite {
				// Page two alone matches the stated total, but page one is empty.
				pages[tc.source] = `<span class="pager-summary">Page: 1 of 2 (1 vehicle)</span>`
				pages[next] = strings.Replace(tc.last, "2 vehicles", "1 vehicle", 1)
				if partial := run(); len(partial.Items) != 0 || len(partial.Errors) == 0 {
					t.Fatal("empty first page accepted")
				}
				pages[tc.source] = tc.first
				badPages = append(badPages,
					strings.Replace(tc.last, "2 vehicles", "3 vehicles", 1),
					strings.Replace(tc.last, "Stock #: 11556", "Stock #: N/A", 1),
					strings.Replace(tc.last, "Stock #: 11556", "Stock #: NUMBER", 1),
					strings.Replace(tc.last, "Page: 2 of 2", "Page: 2 of 1", 1),
					strings.Replace(tc.last, "Page: 2 of 2", "", 1),
					strings.Replace(tc.last, "11556", "12008", 1),
					tc.last + tc.last,
				)
			} else {
				badPages = append(badPages,
					rock(2, "UNITS", tc.vin),
					rock(2, "260221", tc.vin),
					rock(2, "270055", "JN1BZ4BH8VM55219!"),
					rock(2, "270055", "1N4BL4DV2TN367802"),
					strings.Replace(tc.last, "270055", "270056", 1),
				)
			}
			for i, bad := range badPages {
				pages[next] = bad
				if result := run(); len(result.Items) != 0 || len(result.Errors) == 0 {
					t.Errorf("incomplete inventory accepted for malformed page %d", i)
				}
			}
		})
	}
}
