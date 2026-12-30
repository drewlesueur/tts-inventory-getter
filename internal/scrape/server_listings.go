package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// ServerListingHost selects the adapter only for a complete, unfiltered listing.
func ServerListingHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.ForceQuery || u.RawQuery != "" ||
		strings.TrimSuffix(u.EscapedPath(), "/") != "/inventory" {
		return ""
	}
	switch host := strings.ToLower(u.Host); host {
	case "cardomemi.com", "garagemahalmotors.com":
		return host
	}
	return ""
}

func (s Service) scrapeServerListings(ctx context.Context, source, host string, limit int, opts Options) RunResult {
	var items []model.InventoryItem
	var err error
	if s.Fetcher == nil {
		err = fmt.Errorf("listing fetcher unavailable")
	} else if host == "cardomemi.com" {
		items, err = s.carDomeListings(ctx, source, opts)
	} else {
		items, err = s.garageMahalListings(ctx, source, opts)
	}
	vins, stocks := map[string]bool{}, map[string]bool{}
	for i, raw := range items {
		item := NormalizeItem(source, raw)
		// TapToSign indexes stock without punctuation. Preserve the display
		// value but reject collisions before returning any part of the pull.
		key := listingStockSeparator.ReplaceAllString(strings.ToUpper(item.StockID), "")
		if validVINCandidate(raw.VIN) == "" || !listingVIN.MatchString(item.VIN) ||
			vins[item.VIN] || stocks[key] || key == "" || (host == "cardomemi.com" && key == item.VIN) {
			err = fmt.Errorf("missing or duplicate vehicle identity at listing %d", i+1)
			break
		}
		vins[item.VIN], stocks[key] = true, true
		items[i] = applyItemAliases(item, opts.DealershipID, source)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return RunResult{Errors: []model.StructuredError{{Code: "INCOMPLETE_LISTINGS", Message: err.Error(), ItemURL: source}}}
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return RunResult{Items: items}
}

var listingVIN = regexp.MustCompile(`^[A-HJ-NPR-Z0-9]{17}$`)
var listingStockSeparator = regexp.MustCompile(`[^A-Z0-9]`)
var garageCount = regexp.MustCompile(`^([0-9]+)\s+vehicles? available$`)

// Garage Mahal renders every listing link in the first response. The slugs
// are not vehicle identifiers. Only the detail JSON-LD supplies a reliable VIN.
func (s Service) garageMahalListings(ctx context.Context, source string, opts Options) ([]model.InventoryItem, error) {
	body, err := s.Fetcher.Fetch(ctx, source)
	if err != nil {
		return nil, err
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	count := garageCount.FindStringSubmatch(strings.TrimSpace(doc.Find(`[role="status"]`).First().Text()))
	links := doc.Find(`main a[href^="/inventory/"]`)
	if count == nil || links.Length() == 0 || count[1] != strconv.Itoa(links.Length()) {
		return nil, fmt.Errorf("Garage Mahal listing total does not match %d links", links.Length())
	}
	var items []model.InventoryItem
	for i := range links.Nodes {
		href, _ := links.Eq(i).Attr("href")
		detailURL := "https://garagemahalmotors.com" + href
		body, err := s.Fetcher.Fetch(ctx, detailURL)
		if err != nil {
			return nil, fmt.Errorf("Garage Mahal detail %d: %w", i+1, err)
		}
		detail, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		// A redirect to another available car must not silently replace a
		// missing listing. The site's canonical host can be localhost.
		if canonical, ok := detail.Find(`link[rel="canonical"]`).Attr("href"); ok {
			u, err := url.Parse(canonical)
			if err != nil || u.EscapedPath() != href {
				return nil, fmt.Errorf("Garage Mahal detail %d does not match its listing", i+1)
			}
		}
		type vehicle struct {
			Type string `json:"@type"`
			Name, Manufacturer, Model, VehicleModelDate, VehicleIdentificationNumber string
			Color, Image, FuelType, VehicleTransmission, DriveWheelConfiguration string
			MileageFromOdometer struct { Value json.Number }
			Offers struct {
				Price json.Number
				Availability string
			}
		}
		var car vehicle
		detail.Find(`script[type="application/ld+json"]`).EachWithBreak(func(_ int, script *goquery.Selection) bool {
			var candidate vehicle
			if json.Unmarshal([]byte(script.Text()), &candidate) == nil && candidate.Type == "Car" {
				car = candidate
				return false
			}
			return true
		})
		if suffix := href[strings.LastIndex(href, "-")+1:]; listingVIN.MatchString(strings.ToUpper(suffix)) &&
			!strings.EqualFold(suffix, car.VehicleIdentificationNumber) {
			return nil, fmt.Errorf("Garage Mahal detail %d has a different VIN", i+1)
		}
		if car.VehicleIdentificationNumber == "" || car.Offers.Availability != "https://schema.org/InStock" || car.Offers.Price == "" {
			return nil, fmt.Errorf("Garage Mahal detail %d missing available car or price", i+1)
		}
		items = append(items, model.InventoryItem{
			URL: detailURL, VIN: car.VehicleIdentificationNumber, Title: car.Name,
			Year: car.VehicleModelDate, Make: car.Manufacturer, Model: car.Model,
			Color: car.Color, Price: car.Offers.Price.String(), Mileage: car.MileageFromOdometer.Value.String(),
			Transmission: car.VehicleTransmission, DriveType: car.DriveWheelConfiguration, FuelType: car.FuelType,
			PrimaryImage: car.Image, Images: []string{car.Image},
		})
		if opts.Progress != nil {
			opts.Progress(Progress{Stage: "details_progress", TotalItems: links.Length(), DetailsChecked: len(items), DetailsTotal: links.Length()})
		}
	}
	return items, nil
}

var carDomeCounts = regexp.MustCompile(`"totalHits":([0-9]+),"pageCount":([0-9]+),"firstPage":([0-9]+)`)

type carDomeVehicle struct {
	VIN, Make, Model, Engine, Transmission, Drivetrain string
	Year json.Number `json:"make_year"`
	Stock string `json:"stock_number"`
	Trim string `json:"car_trim"`
	Color string `json:"exterior_color"`
	Photos []string `json:"webp_images"`
	Price, Odometer json.Number
}

// The first page contains more rows than subsequent pages. Use the server's
// page and hit counts, and join the response's React data to the public table.
func (s Service) carDomeListings(ctx context.Context, source string, opts Options) ([]model.InventoryItem, error) {
	var items []model.InventoryItem
	total, pages := 0, 0
	for page := 1; ; page++ {
		pageURL := strings.TrimSuffix(source, "#")
		if page > 1 {
			// Bursts of page requests cause the site to return a challenge instead of inventory.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(7 * time.Second):
			}
			pageURL = fmt.Sprintf("%s?page=%d", pageURL, page)
		}
		body, err := s.Fetcher.Fetch(ctx, pageURL)
		if err != nil {
			return nil, fmt.Errorf("CarDome page %d: %w", page, err)
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		if strings.Contains(doc.Find("title").Text(), "Checking your browser") {
			return nil, fmt.Errorf("CarDome page %d returned a browser challenge", page)
		}
		var flight strings.Builder
		doc.Find("script").Each(func(_ int, script *goquery.Selection) {
			data, ok := strings.CutPrefix(script.Text(), "self.__next_f.push([1,")
			var chunk string
			if ok && json.NewDecoder(strings.NewReader(data)).Decode(&chunk) == nil {
				flight.WriteString(chunk)
			}
		})
		counts := carDomeCounts.FindStringSubmatch(flight.String())
		_, data, found := strings.Cut(flight.String(), `{"vehicles":`)
		var cars []carDomeVehicle
		if !found || counts == nil || counts[3] != strconv.Itoa(page) ||
			json.NewDecoder(strings.NewReader(data)).Decode(&cars) != nil || len(cars) == 0 {
			return nil, fmt.Errorf("CarDome page %d missing listing data", page)
		}
		if page == 1 {
			total, _ = strconv.Atoi(counts[1])
			pages, _ = strconv.Atoi(counts[2])
		}
		// The public next-page link is independent of the embedded totals.
		// Never treat a page that still advertises more results as final.
		if next, ok := doc.Find(`a[rel="next"]`).Attr("href"); ok && (page == pages || next != fmt.Sprintf("?page=%d", page+1)) {
			return nil, fmt.Errorf("CarDome page %d inconsistent next page", page)
		}
		rows := doc.Find("table tbody tr")
		if counts[1] != strconv.Itoa(total) || counts[2] != strconv.Itoa(pages) || pages < page ||
			rows.Length() != len(cars) || len(items)+len(cars) > total {
			return nil, fmt.Errorf("CarDome page %d inconsistent listing counts", page)
		}
		for i, car := range cars {
			cells := rows.Eq(i).Find("td")
			link := cells.First().Find("a")
			href, _ := link.Attr("href")
			if cells.Eq(5).Text() != car.VIN || cells.Eq(4).Text() != car.Stock || isMissingStockID(car.Stock) ||
				!strings.HasSuffix(href, "-"+car.VIN) ||
				!strings.HasPrefix(href, "https://cardomemi.com/inventory/") {
				return nil, fmt.Errorf("CarDome page %d row %d inconsistent identity", page, i+1)
			}
			item := model.InventoryItem{
				URL: href, Title: strings.ReplaceAll(link.Text(), "®", ""), VIN: car.VIN, StockID: car.Stock,
				Year: car.Year.String(), Make: car.Make, Model: car.Model, Style: car.Trim,
				Color: car.Color, Price: car.Price.String(), Mileage: car.Odometer.String(),
				Engine: car.Engine, Transmission: car.Transmission, DriveType: car.Drivetrain,
			}
			for _, photo := range car.Photos {
				item.Images = append(item.Images, "https://images.app.ridemotive.com/"+photo)
			}
			items = append(items, item)
		}
		reportProgress(opts, "pages_collected", len(items))
		if page == pages {
			break
		}
	}
	if len(items) != total {
		return nil, fmt.Errorf("CarDome returned %d of %d listings", len(items), total)
	}
	return items, nil
}
