package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

const frankmanInventoryFeedURL = "https://frankmanmotors.com/ai/inventory.json"

// Inventory changes daily. Allow one missed daily refresh before rejecting the snapshot.
const frankmanMaxFeedAge = 48 * time.Hour

// Match TapToSign's inventory importer, which strips non-ASCII-alphanumeric characters before uppercasing.
var frankmanStockSeparators = regexp.MustCompile(`[^A-Za-z0-9]`)

func isFrankmanURL(u *url.URL) bool {
	if u.User != nil || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "frankmanmotors.com" || host == "www.frankmanmotors.com"
}

// FrankmanInventoryScope recognizes the full and FMC Certified inventory URLs.
func FrankmanInventoryScope(raw string) (certifiedOnly, supported bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !isFrankmanURL(u) ||
		strings.TrimSuffix(u.EscapedPath(), "/") != "/inventory" {
		return false, false
	}
	if u.RawQuery == "" {
		return false, true
	}
	query, err := url.ParseQuery(u.RawQuery)
	condition := query["condition"]
	certified := err == nil && len(query) == 1 && len(condition) == 1 && condition[0] == "certified"
	return certified, certified
}

type frankmanFeedVehicle struct {
	VIN          string `json:"vin"`
	Stock        string `json:"stock"`
	Name         string `json:"name"`
	Year         json.Number `json:"year"`
	Make         string `json:"make"`
	Model        string `json:"model"`
	Trim         string `json:"trim"`
	Price        json.Number `json:"price_usd"`
	Mileage      json.Number `json:"mileage"`
	Color        string `json:"exterior_color"`
	Body         string `json:"body"`
	Fuel         string `json:"fuel"`
	Engine       string `json:"engine"`
	Drivetrain   string `json:"drivetrain"`
	Transmission string `json:"transmission"`
	URL          string `json:"url"`
	Image        string `json:"image"`
	Certified    json.RawMessage `json:"fmc_certified"`
}

func decodeFrankmanInventory(body []byte, dealerID string, certifiedOnly bool, now time.Time) ([]model.InventoryItem, time.Time, error) {
	var feed struct {
		Count    *int                  `json:"count"`
		Vehicles []frankmanFeedVehicle `json:"vehicles"`
		Generated string               `json:"generated"`
	}
	if err := json.Unmarshal(body, &feed); err != nil {
		return nil, time.Time{}, fmt.Errorf("invalid inventory feed: %w", err)
	}
	if feed.Count == nil || feed.Vehicles == nil {
		return nil, time.Time{}, fmt.Errorf("inventory feed is missing the vehicle count or list")
	}
	if *feed.Count != len(feed.Vehicles) {
		return nil, time.Time{}, fmt.Errorf("inventory feed contains %d vehicles and reports a count of %d", len(feed.Vehicles), *feed.Count)
	}
	generated, err := time.Parse(time.RFC3339, feed.Generated)
	if err != nil || generated.After(now.Add(5*time.Minute)) {
		return nil, time.Time{}, fmt.Errorf("inventory feed has an invalid generation timestamp")
	}
	deadline := generated.Add(frankmanMaxFeedAge)
	if !now.Before(deadline) {
		return nil, time.Time{}, fmt.Errorf("inventory feed generated at %s is 48 hours old or older", generated.UTC().Format(time.RFC3339))
	}
	seenVINs := make(map[string]bool, len(feed.Vehicles))
	seenStocks := make(map[string]bool, len(feed.Vehicles))
	// Validate even the rows that will be excluded from a Certified pull.
	for i := range feed.Vehicles {
		row := &feed.Vehicles[i]
		vin := strings.ToUpper(strings.TrimSpace(row.VIN))
		stock := strings.TrimSpace(row.Stock)
		stockKey := strings.ToUpper(frankmanStockSeparators.ReplaceAllString(stock, ""))
		if vin == "" || stockKey == "" || seenVINs[vin] || seenStocks[stockKey] {
			return nil, time.Time{}, fmt.Errorf("missing or duplicate vehicle identity for VIN %q and stock %q", vin, stock)
		}
		detail, err := url.Parse(row.URL)
		if err != nil || detail.Scheme != "https" || !isFrankmanURL(detail) || strings.Contains(vin, "/") ||
			!strings.EqualFold(strings.TrimSuffix(detail.Path, "/"), "/listing/"+vin) {
			return nil, time.Time{}, fmt.Errorf("invalid listing URL for stock %q", stock)
		}
		seenVINs[vin], seenStocks[stockKey] = true, true
		if certifiedOnly {
			switch string(row.Certified) {
			case "true", "false":
			default:
				return nil, time.Time{}, fmt.Errorf("missing or invalid FMC Certified status for stock %q", stock)
			}
		}
		row.VIN, row.Stock = vin, stock
	}

	items := make([]model.InventoryItem, 0, len(feed.Vehicles))
	for i := range feed.Vehicles {
		row := &feed.Vehicles[i]
		if certifiedOnly && string(row.Certified) == "false" {
			continue
		}
		var images []string
		if row.Image != "" {
			images = []string{row.Image}
		}
		price := row.Price.String()
		items = append(items, model.InventoryItem{
			DealerID: dealerID, VIN: row.VIN, StockID: row.Stock, Stock: row.Stock,
			URL: row.URL, Website: row.URL, Title: row.Name,
			Year: row.Year.String(), Make: row.Make, Model: row.Model, Style: row.Trim,
			Price: price, VehicleListPrice: price, Mileage: row.Mileage.String(),
			Color: row.Color, BodyType: row.Body, FuelType: row.Fuel, Engine: row.Engine,
			DriveType: row.Drivetrain, Transmission: row.Transmission,
			Image: row.Image, PrimaryImage: row.Image, Images: images, PhotoURLs: images,
		})
	}
	return items, deadline, nil
}

// FetchFrankmanInventory reads the complete public feed before returning any items.
func FetchFrankmanInventory(ctx context.Context, dealerID string, certifiedOnly bool) ([]model.InventoryItem, error) {
	items, _, err := fetchFrankmanInventory(ctx, dealerID, certifiedOnly)
	return items, err
}

func fetchFrankmanInventory(ctx context.Context, dealerID string, certifiedOnly bool) ([]model.InventoryItem, time.Time, error) {
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, frankmanInventoryFeedURL, nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, time.Time{}, fmt.Errorf("inventory feed returned HTTP %d", resp.StatusCode)
	}
	const maxFeedBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFeedBytes+1))
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(body) > maxFeedBytes {
		return nil, time.Time{}, fmt.Errorf("inventory feed exceeded size limit")
	}
	return decodeFrankmanInventory(body, dealerID, certifiedOnly, time.Now())
}
