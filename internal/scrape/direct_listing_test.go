package scrape

import (
	"context"
	"strings"
	"testing"
)

func runListingFixture(t *testing.T, name, source string, pages map[string]string) RunResult {
	t.Helper()
	site := inventoryLinkTemplate(t, name)
	f := pageFetcher{pages: pages}
	svc := Service{Fetcher: f, DetailFetcher: HTMLDetailFetcher{Fetcher: f}, Extractors: []Extractor{LoopHTMLExtractor{}, DOMExtractor{}, NextDataExtractor{}, RegexExtractor{}}}
	result := svc.ScrapeOnce(context.Background(), source, site)
	if len(result.Errors) > 0 {
		t.Fatalf("%s: %v", name, result.Errors)
	}
	return result
}

func TestAtlantaInventoryPage(t *testing.T) {
	const source = "https://atlantausedcarsinc.com/inventory?clearall=1"
	page := `<ul><li>Inventory</li></ul><div class="i08r-invMainCell">
 <a href="/vdp/123/Used-Audi"><h2 class="i08r_vehicleTitle">2020 Audi A4</h2></a>
 <p class="i08r_optStock">Stock #: 053941</p><p class="i08r_optVin">VIN: WAUGMAF47LA053941</p>
 <div class="i08r_priceWrap"><span class="price-2">$17,589</span></div></div>`
	r := runListingFixture(t, atlantaSite, source, map[string]string{source: page})
	if len(r.Items) != 1 || r.Items[0].VIN != "WAUGMAF47LA053941" || r.Items[0].StockID != "053941" {
		t.Fatalf("wrong cards: %+v", r.Items)
	}
}

func TestMesaFollowsOnlyLocalEnglishInventory(t *testing.T) {
	const source = "https://www.cactusjacksauto.com/locations/mesa/?utm_source=website"
	const listing = "https://www.cactusjacksauto.com/inventory/?location=cactus-jacks-auto-mesa"
	const detail = "/inventory/ford/fiesta/2017/cactus-jacks-auto-mesa/56275B/"
	card := `<article><p class="heading-5">$10,550</p><a href="` + detail + `">2017 Ford Fiesta SE</a><p class="note">99,402 mi · Blue</p></article>`
	page := card + `<a href="/es/inventory/?location=cactus-jacks-auto-mesa&amp;page=2">Español</a>
 <a data-listing="page" href="/inventory/?location=other&amp;page=2">Other</a>
 <a data-listing="page" href="/inventory/?location=cactus-jacks-auto-mesa&amp;page=2">2</a>`
	r := runListingFixture(t, mesaSite, source, map[string]string{
		listing:             page,
		listing + "&page=2": strings.ReplaceAll(card, "56275B", "56276B"),
		"https://www.cactusjacksauto.com" + detail:                                         `<p>99,402 miles · Stock #56275B · VIN 3FADP4BJ4HM156275</p>`,
		"https://www.cactusjacksauto.com" + strings.ReplaceAll(detail, "56275B", "56276B"): `<p>Stock #56276B · VIN 3FADP4BJ4HM156276</p>`,
	})
	if len(r.Items) != 2 || r.Items[1].StockID != "56276B" || r.Items[0].Color != "Blue" || r.Items[0].Mileage != "99,402 mi" {
		t.Fatalf("wrong Mesa listings: %+v", r.Items)
	}
}

func TestChoiceInventoryUsesVINInsteadOfPostID(t *testing.T) {
	const root = "https://choiceautout.com/"
	card := `<div data-elementor-type="loop-item" class="e-loop-item vehicle type-vehicle"><h1><a href="https://choiceautout.com/vehicle/830/">2018 Toyota Highlander</a></h1><li class="elementor-icon-list-item"><span class="elementor-icon-list-text">15995</span></li><img src="/car.jpg"></div>`
	detail := `<span class="elementor-icon-list-text">VIN 5TDDZRFHXJS833652</span><span class="elementor-icon-list-text">Miles 101841</span>`
	r := runListingFixture(t, choiceAutoSite, root, map[string]string{
		root + "listing/":        card + `<div class="e-load-more-anchor" data-page="1" data-max-page="2"></div>`,
		root + "listing/page/2/": strings.ReplaceAll(card, "830", "831") + `<div class="e-load-more-anchor" data-page="2" data-max-page="2" data-next-page="/listing/page/3/"></div>`,
		root + "vehicle/830/":    detail, root + "vehicle/831/": strings.ReplaceAll(detail, "833652", "833653"),
	})
	if len(r.Items) != 2 || r.Items[0].VIN != "5TDDZRFHXJS833652" || r.Items[0].Stock != r.Items[0].VIN || r.Items[0].Mileage != "101841" {
		t.Fatalf("wrong Choice listings: %+v", r.Items)
	}
}

func TestMountainInventoryBootstrap(t *testing.T) {
	const source = "https://mountainautoslc.com/inventory"
	page := `<script>angular.module("app.inventory").factory("BootstrapService", function(){return {vehicles: [
 {"notForSale":true},{"listingId":515399,"year":2026,"make":"TESLA","model":"MODEL Y","vin":"7SAYGDEE5TF521251","stockNumber":"11149","mileage":3860,
 "priceSlots":[{"slotType":"default","strikeThrough":true,"value":"$70,000"},{"slotType":"default","value":"$61,990"}]}
 ]};});</script>`
	r := runListingFixture(t, mountainAutoSite, source, map[string]string{source: page})
	if len(r.Items) != 1 || r.Items[0].Price != "$61,990" || r.Items[0].Model != "MODEL Y" || !strings.HasSuffix(r.Items[0].URL, "/515399/2026-TESLA-MODEL-Y") {
		t.Fatalf("wrong bootstrap: %+v", r.Items)
	}
	if _, err := mountainAutoListings("<script>vehicles: []</script>"); err == nil {
		t.Fatal("unrelated script accepted")
	}
}

func TestUltimateCurrentPriceAndAvailability(t *testing.T) {
	const root = "https://www.ultimatepowersportsaz.com/"
	card := `<article class="gx-vehicle-card"><h2 class="gx-vehicle-card__title"><a href="/vehicle/123/DEALER-SERVICED/">2017 Jaguar F-PACE</a></h2><div class="gx-vehicle-card__price"><span class="gt-org-price">$23,000</span><span class="gt-now-price">$19,000</span></div></article>`
	sold := strings.NewReplacer("123", "456", "$19,000", "Sold").Replace(card)
	r := runListingFixture(t, ultimateSite, root+"?utm_campaign=gbp", map[string]string{
		root + "?showall=true":                card + sold,
		root + "vehicle/123/DEALER-SERVICED/": `<dl class="gx-vdp__fact"><dt>VIN</dt><dd>ZHWUT4ZF0LLA12959</dd><dt>Mileage</dt><dd>84,376</dd></dl>`,
	})
	if len(r.Items) != 1 || r.Items[0].VIN != "ZHWUT4ZF0LLA12959" || r.Items[0].Mileage != "84,376" || r.Items[0].Price != "$19,000" {
		t.Fatalf("wrong Ultimate listings: %+v", r.Items)
	}
}

func TestDirectInventoryDoesNotChangeSharedService(t *testing.T) {
	httpFetcher := NewHTTPFetcher()
	curl := &CurlFetcher{Fallback: httpFetcher}
	svc := Service{Fetcher: curl, DetailFetcher: HTMLDetailFetcher{Fetcher: curl}, BatchDetailFetcher: &BatchDetailFetcher{}}
	direct := svc.directListingService(ultimateSite)
	if direct.BatchDetailFetcher != nil || direct.Fetcher == curl {
		t.Fatal("browser path still active")
	}
	if _, hasCookiePath := direct.Fetcher.(interface {
		FetchWithCookie(context.Context, string, string) (string, error)
	}); hasCookiePath {
		t.Fatal("expected plain HTTP for direct listings")
	}
	if svc.Fetcher != curl || svc.BatchDetailFetcher == nil || httpFetcher.client.Timeout >= ultimateHTTPTimeout {
		t.Fatal("shared service changed")
	}
	if other := svc.directListingService("other"); other.Fetcher != curl || other.BatchDetailFetcher == nil {
		t.Fatal("changed unrelated dealer")
	}
	httpFetcher.ProxyURL = "http://proxy.invalid"
	if svc.directListingService(mesaSite).Fetcher != curl {
		t.Fatal("bypassed configured proxy")
	}
}

func TestChoiceRejectsUnverifiedPostID(t *testing.T) {
	site := inventoryLinkTemplate(t, choiceAutoSite)
	const card = `<div class="e-loop-item type-vehicle"><h1><a href="/vehicle/830/">2018 Toyota Highlander</a></h1></div>`
	f := pageFetcher{map[string]string{
		site.BaseURL:                            card + strings.ReplaceAll(card, "830", "831"),
		"https://choiceautout.com/vehicle/831/": `<span class="elementor-icon-list-text">VIN 5TDDZRFHXJS833652</span>`,
	}}
	svc := Service{Fetcher: f, DetailFetcher: HTMLDetailFetcher{Fetcher: f}, Extractors: []Extractor{DOMExtractor{}}}
	r := svc.ScrapeOnce(context.Background(), site.BaseURL, site)
	if len(r.Errors) == 0 || r.Errors[0].Code != "DETAIL_FETCH_FAILED" {
		t.Fatalf("expected missing VIN error, got %v", r.Errors)
	}
	if len(r.Items) != 1 || r.Items[0].StockID != "5TDDZRFHXJS833652" {
		t.Fatalf("expected only verified vehicle, got %+v", r.Items)
	}
}

func TestInventoryPaginationKeepsFilters(t *testing.T) {
	for _, tc := range []struct{ name, source, html, want string }{
		{mesaSite, "https://www.cactusjacksauto.com/inventory/?location=cactus-jacks-auto-mesa&make=ford&page=2",
			`<a data-listing="page" href="/inventory/?location=cactus-jacks-auto-mesa&amp;page=3">3</a>`,
			"https://www.cactusjacksauto.com/inventory/?location=cactus-jacks-auto-mesa&make=ford&page=3"},
		{choiceAutoSite, "https://choiceautout.com/listing/?make=ford&make=toyota",
			`<div class="e-load-more-anchor" data-page="1" data-max-page="2"></div>`,
			"https://choiceautout.com/listing/page/2/?make=ford&make=toyota"},
	} {
		got := extractNextPageURLs(tc.source, tc.html, inventoryLinkTemplate(t, tc.name))
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("got %v, want %s", got, tc.want)
		}
	}
}
