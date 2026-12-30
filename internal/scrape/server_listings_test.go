package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

type listingResponses map[string]string

func (responses listingResponses) Fetch(_ context.Context, raw string) (string, error) {
	if body, ok := responses[raw]; ok {
		return body, nil
	}
	return "", fmt.Errorf("unexpected fetch %s", raw)
}

func TestCarDomeCompletePages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const source = "https://cardomemi.com/inventory"
		page := func(n int, stock, vin string) string {
			chunk, _ := json.Marshal(fmt.Sprintf(`{"vehicles":[{"vin":%q,"stock_number":%q,"price":38070,"webp_images":["photo"]}]}
{"totalHits":2,"pageCount":2,"firstPage":%d}`, vin, stock, n))
			return fmt.Sprintf(`<table><tbody><tr><td><a href="%s/car-%s">2026 GMC Acadia</a></td>
<td>Used</td><td>$38,070</td><td></td><td>%s</td><td>%s</td></tr></tbody></table>
<script>self.__next_f.push([1,%s])</script>`, source, vin, stock, vin, chunk)
		}
		first := page(1, "YO-4280", "1GKENPKS6TJ190372")
		last := page(2, "YO-4243", "1C6SRFGP3TN201958")
		responses := listingResponses{source: first, source+"?page=2": last}
		service := Service{Fetcher: responses}
		result := service.ScrapeOnce(t.Context(), source, config.SiteConfig{})
		if len(result.Items) != 2 || result.Items[1].StockID != "YO-4243" || result.Items[1].VIN != "1C6SRFGP3TN201958" ||
			result.Items[0].PrimaryImage != "https://images.app.ridemotive.com/photo" {
			t.Fatalf("incomplete listing: %+v", result)
		}
		for _, body := range []string{
			"<title>Checking your browser</title>", first,
			strings.Replace(last, `totalHits\":2`, `totalHits\":3`, 1),
			strings.Replace(last, `pageCount\":2`, `pageCount\":1`, 1),
			last + `<a href="?page=3" rel="next">Next</a>`,
			strings.Replace(last, "/car-1C6SRFGP3TN201958", "/car-1GKENPKS6TJ190372", 1),
			strings.ReplaceAll(last, "YO-4243", "YO-4280"),
			strings.ReplaceAll(last, "YO-4243", "yo4280"),
			strings.ReplaceAll(last, "YO-4243", "---"),
			strings.ReplaceAll(last, "1C6SRFGP3TN201958", "1GKENPKS6TJ190372"),
		} {
			responses[source+"?page=2"] = body
			if r := service.ScrapeOnce(t.Context(), source, config.SiteConfig{}); len(r.Items) != 0 || len(r.Errors) == 0 {
				t.Fatalf("incomplete pull returned %+v", r)
			}
		}
	})
}

func TestGarageMahalDetailIdentity(t *testing.T) {
	const source = "https://garagemahalmotors.com/inventory"
	const car = `<script type="application/ld+json">{"@type":"Car","name":"2008 Lexus RX","vehicleIdentificationNumber":"JTJHW31U782068118","offers":{"price":4999,"availability":"https://schema.org/InStock"}}</script>`
	responses := listingResponses{
		source: `<main><p role="status">2<!-- --> vehicles available</p><a href="/inventory/a"></a><a href="/inventory/b"></a></main>`,
		source+"/a": car,
		source+"/b": strings.Replace(car, "JTJHW31U782068118", "5YJYGDEE1MF089160", 1),
	}
	service := Service{Fetcher: responses}
	result := service.ScrapeOnce(t.Context(), source, config.SiteConfig{})
	if len(result.Items) != 2 || result.Items[1].StockID != "5YJYGDEE1MF089160" || result.Items[0].Price != "4999" {
		t.Fatalf("unexpected detail result: %+v", result)
	}
	responses[source] = strings.Replace(responses[source], "2<!--", "3<!--", 1)
	if r := service.ScrapeOnce(t.Context(), source, config.SiteConfig{}); len(r.Items) != 0 || len(r.Errors) == 0 {
		t.Fatal("missing link was accepted")
	}
	responses[source] = strings.Replace(responses[source], "3<!--", "2<!--", 1)
	second := responses[source+"/b"]
	for _, body := range []string{
		car, "unavailable", strings.Replace(second, "InStock", "SoldOut", 1),
		`<link rel="canonical" href="/inventory/c">` + second,
	} {
		responses[source+"/b"] = body
		if r := service.ScrapeOnce(t.Context(), source, config.SiteConfig{}); len(r.Items) != 0 || len(r.Errors) == 0 {
			t.Fatalf("incomplete pull returned %+v", r)
		}
	}
}
