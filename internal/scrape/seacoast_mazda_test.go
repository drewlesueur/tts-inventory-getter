package scrape

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

func TestSeacoastMazdaInventory(t *testing.T) {
	const source = "https://www.seacoastmazda.com/searchnew.aspx"
	site, err := config.NewLoader("../../configs/sites").LoadByName("url::www.seacoastmazda.com/searchnew.aspx")
	if err != nil || !site.RequiresLiveInventory() {
		t.Fatalf("expected live Seacoast template: %v", err)
	}
	const shell = `<script id="dealeron_tagging_data">{"dealerId":"20146","pageId":1561310}</script><div class="vhcliaa"></div>`
	svc := Service{
		Fetcher: pageFetcher{pages: map[string]string{source: shell}},
		Extractors: []Extractor{DOMExtractor{}, RegexExtractor{}},
	}
	const card = `{"VehicleCard":{"VehicleVin":"JM1BPAAL4V1918063","VehicleStockNumber":"N8545","VehicleDetailUrl":"/new-Mazda3","VehicleYear":2027,"VehicleMake":"Mazda","VehicleModel":"Mazda3"}}`
	const transit = `{"VehicleCard":{"VehicleVin":"3MVDMBAL1TM254441","VehicleInTransit":true,"VehicleStockNumber":""}}`
	const page = `{"Paging":{"PaginationDataModel":{"PageNumber":%s,"TotalPages":2,"TotalCount":2}},"DisplayCards":[%s]}`
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	for _, tc := range []struct {
		name, second, wantError string
		status int
	}{
		{"stocked and in transit", card, "", 200},
		{"stocked in transit", strings.Replace(card, `"VehicleStockNumber"`, `"VehicleInTransit":true,"VehicleStockNumber"`, 1), "", 200},
		{"placeholder stock", strings.Replace(card, "N8545", "NULL", 1), "missing", 200},
		{"browser", card, "", 200},
		{"cookie fetch", card, "", 200},
		{"access denied", "", "status 403", 403},
		{"missing vehicle", "", "1 of 2", 200},
		{"repeated VIN", transit, "duplicate", 200},
		{"unassigned stock", strings.Replace(card, "N8545", "", 1), "missing DealerOn stock", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			http.DefaultTransport = carsCommerceFixtureTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/vhcliaa/vehicle-pages/cosmos/srp/vehicles/20146/1561310" || r.URL.Query().Get("host") != "www.seacoastmazda.com" {
					return nil, fmt.Errorf("unexpected API request %s", r.URL)
				}
				number := r.URL.Query().Get("pt")
				row, status := transit, 200
				if number == "2" {
					row, status = tc.second, tc.status
				}
				body := fmt.Sprintf(page, number, row)
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			service := svc
			switch tc.name {
			case "browser":
				service.Browser = &staticBrowser{html: shell}
			case "cookie fetch":
				service.Fetcher = cookieAwareStaticFetcher{html: shell}
			}
			result := service.ScrapeOnce(context.Background(), source, site)
			if tc.wantError != "" {
				if len(result.Items) != 0 || len(result.Errors) == 0 || !strings.Contains(result.Errors[0].Message, tc.wantError) {
					t.Fatalf("expected no import and %q, got %d items, %v", tc.wantError, len(result.Items), result.Errors)
				}
				return
			}
			if len(result.Errors) != 0 || len(result.Items) != 1 || result.Items[0].VIN != "JM1BPAAL4V1918063" || result.Items[0].StockID != "N8545" {
				t.Fatalf("expected one stocked Mazda, got %+v, %v", result.Items, result.Errors)
			}
		})
	}
}
