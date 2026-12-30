package scrape

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

// DealerCarSearch sites paginate via a JS form POST (changePage/applyFiltersApi)
// with no crawlable hrefs. The only signals are the "Page: X of Y" pager text
// and GET ?page=N support — ?PageNumber=N is ignored and re-serves page 1.
func TestScrapeOnce_SynthesizesDealerCarSearchPageURLs(t *testing.T) {
	card := func(n, stock, title string) string {
		return `<div class="i08r-invBox">` +
			`<h4 class="i08r_vehicleTitle"><a href="/vdp/2419383` + n + `/Used-` + title + `-for-sale">` + title + `</a></h4>` +
			`<p class="i08r_optStock"><label>Stock #:</label> ` + stock + `</p>` +
			`<p class="i08r_optMileage"><label>Mileage:</label> 93,821</p>` +
			`<div class="i08r_priceWrap"><span class="price-2">$29,995.00</span></div>` +
			`<img class="i08r_mainImg" data-src="https://imagescdn.dealercarsearch.com/Media/952/car` + n + `.jpg"/>` +
			`</div>`
	}
	pager := func(cur string) string {
		return `<div class="i08r_pager update-pager">` +
			`<button onClick="changePage(this)" value="0">Prev</button>` +
			`<span class="pager-summary">Page: ` + cur + ` of 3 (3 vehicles)</span>` +
			`<button onClick="changePage(this)" value="2">Next</button></div>`
	}
	page := func(n, stock, title, cur string) string {
		return `<html><body>` + card(n, stock, title) + pager(cur) + `</body></html>`
	}

	site := config.SiteConfig{}
	site.ListPage.CardSelector = ".i08r-invBox"
	site.ListPage.TitleSelector = ".i08r_vehicleTitle"
	site.ListPage.URLSelector = "a[href*='/vdp/']"
	site.ListPage.StockSelector = ".i08r_optStock"
	site.ListPage.PriceSelector = ".i08r_priceWrap .price-2"
	site.ListPage.MileageSelector = ".i08r_optMileage"
	site.ListPage.ImageSelector = "img.i08r_mainImg"

	svc := Service{
		Fetcher: pageFetcher{pages: map[string]string{
			"https://fiuzamotors.test/newandusedcars":        page("1", "L1032599", "2022-Acura-MDX", "1"),
			"https://fiuzamotors.test/newandusedcars?page=2": page("2", "L2007522", "2012-Audi-A3", "2"),
			"https://fiuzamotors.test/newandusedcars?page=3": page("3", "L2011579A", "2014-Audi-A4", "3"),
		}},
		DetailFetcher: HTMLDetailFetcher{Fetcher: pageFetcher{}},
		Extractors:    []Extractor{DOMExtractor{}},
		Concurrency:   1,
	}

	res := svc.ScrapeOnce(context.Background(), "https://fiuzamotors.test/newandusedcars", site)
	if len(res.Items) != 3 {
		t.Fatalf("expected 3 items across ?page=N pages got %d errs=%+v", len(res.Items), res.Errors)
	}
	// The label must be stripped from the mileage cell.
	for _, it := range res.Items {
		if it.Mileage != "93,821" {
			t.Fatalf("expected mileage 93,821 got %q", it.Mileage)
		}
	}
}

type dealerGridPages struct {
	pages map[string]string
	requests []string
}

func (f *dealerGridPages) Fetch(_ context.Context, raw string) (string, error) {
	f.requests = append(f.requests, raw)
	return f.pages[raw], nil
}

func TestDealerGridPageTransitions(t *testing.T) {
	const base = "https://fiuzamotors.com/newandusedcars?clearall=1"
	site, err := config.NewLoader("../../configs/sites").LoadByName("url::fiuzamotors.com/newandusedcars")
	if err != nil { t.Fatal(err) }
	f := &dealerGridPages{pages:map[string]string{}}
	var urls []string
	for page := 1; page <= 8; page++ {
		raw := base
		if page > 1 { raw += fmt.Sprintf("&page=%d", page) }
		urls = append(urls, raw)
		var html strings.Builder
		fmt.Fprintf(&html, `<span class="pager-summary">Page: %d of 8 (190 vehicles)</span>
			<a href="/specials?page=2">Specials</a><a href="?page=1">First</a>`, page)
		for n := (page-1)*24+1; n <= page*24 && n <= 190; n++ {
			fmt.Fprintf(&html, `<div class="grid-view-card"><a href="/vdp/%[1]d/car"><h4 class="vehicleTitle">2024 Nissan Sentra</h4></a>
				<p class="i13r_optVin">VIN: 1HGCM82633A%06[1]d</p><p class="i13r_optStock">Stock #: STK%[1]d</p></div>`, n)
		}
		f.pages[raw] = html.String()
	}
	svc := Service{Fetcher:f, Extractors:[]Extractor{DOMExtractor{}}}
	result := svc.ScrapeOnce(context.Background(), base, site)
	if len(result.Items) != 190 || result.AdvertisedTotal != 190 || len(result.Errors) > 0 || !slices.Equal(f.requests, urls) {
		t.Fatalf("got %d rows, requests %v, errors %v", len(result.Items), f.requests, result.Errors)
	}
	for i, row := range result.Items {
		if row.VIN != fmt.Sprintf("1HGCM82633A%06d", i+1) || row.StockID != fmt.Sprintf("STK%d", i+1) {
			t.Fatalf("wrong identity at row %d", i+1)
		}
	}
	last := f.pages[urls[7]]
	site.ListPage.MaxItems = 1
	for _, change := range [][2]string{{"190 vehicles","189 vehicles"}, {"000190","000189"}, {"STK190","STK189"}, {"Page: 8","Page: 7"}} {
		f.pages[urls[7]] = strings.Replace(last, change[0], change[1], 1)
		if got := svc.ScrapeOnce(context.Background(), base, site); len(got.Items) != 0 || len(got.Errors) == 0 {
			t.Fatalf("preview accepted invalid final page: %v", change)
		}
	}
}
