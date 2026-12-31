package config

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

type SiteConfig struct {
	DealerCarSearchGrid bool `yaml:"dealerCarSearchGrid,omitempty" json:"dealerCarSearchGrid,omitempty"`
	// Require a fresh count and a unique VIN and assigned stock for every importable vehicle.
	RequireCompleteInventory bool `yaml:"requireCompleteInventory,omitempty" json:"requireCompleteInventory,omitempty"`
	// Allow a live retry for dynamically protected listings with no synced inventory.
	LiveOnCacheMiss bool `yaml:"liveOnCacheMiss,omitempty" json:"liveOnCacheMiss,omitempty"`
	Name       string            `yaml:"name" json:"name"`
	BaseURL    string            `yaml:"baseUrl" json:"baseUrl"`
	ListPage   ListPageConfig    `yaml:"listPage" json:"listPage"`
	DetailPage DetailPageConfig  `yaml:"detailPage" json:"detailPage"`
	Regex      RegexConfig       `yaml:"regex" json:"regex"`
	Discovery  DiscoveryMetadata `yaml:"discovery,omitempty" json:"discovery,omitempty"`
	CarsCommerce *CarsCommerceConfig `yaml:"carsCommerce,omitempty" json:"carsCommerce,omitempty"`
	MotiveSearchKey string `yaml:"motiveSearchKey,omitempty" json:"motiveSearchKey,omitempty"`
	// ExtraCookies is runtime-only (not persisted). Used to inject session cookies
	// like datadome into browser and HTTP fetcher requests.
	ExtraCookies map[string]string `yaml:"-" json:"-"`
}

// CarsCommerceConfig opts a verified listing page into its public inventory API.
type CarsCommerceConfig struct {
	CCID        string `yaml:"ccid" json:"ccid"`
	SearchKey   string `yaml:"searchKey" json:"searchKey"`
	VehicleType string `yaml:"vehicleType" json:"vehicleType"`
	VehicleTypes []string `yaml:"vehicleTypes,omitempty" json:"vehicleTypes,omitempty"`
	ExactVehicleType bool `yaml:"exactVehicleType,omitempty" json:"exactVehicleType,omitempty"`
	SkipUnstockedInTransit bool `yaml:"skipUnstockedInTransit,omitempty" json:"skipUnstockedInTransit,omitempty"`
	StockSortTieBreaker bool `yaml:"stockSortTieBreaker,omitempty" json:"stockSortTieBreaker,omitempty"`
	ExcludeConflictingStock bool `yaml:"excludeConflictingStock,omitempty" json:"excludeConflictingStock,omitempty"`
}

const CRSSite = "crsamerica"

const NorthshoreSite = "url::www.northshoreag.com/chattanooga-inventory.aspx"

// Legacy caches cannot prove complete pagination or in-transit exclusions.
func (s SiteConfig) RequiresLiveInventory() bool {
	return s.RequireCompleteInventory || s.VerifiesListing() || s.Name == CRSSite || IsRedRockNewInventory(s.BaseURL) || (s.CarsCommerce != nil && s.CarsCommerce.SkipUnstockedInTransit)
}

func (s SiteConfig) VerifiesListing() bool {
	return s.DealerCarSearchGrid || s.MotiveSearchKey != ""
}

func (s SiteConfig) LiveInventoryConflict() string {
	if s.DealerCarSearchGrid {
		return "Cache-only configuration prevents verifying all DealerCarSearch pages"
	}
	if s.MotiveSearchKey != "" {
		return "Cache-only configuration prevents verifying the full Motive inventory"
	}
	return "Cache-only configuration prevents a fresh inventory pull"
}

const BentonNewInventory = "https://bentonnissan.com/cars/new-inventory"

// Only tracking parameters leave the inventory scope unchanged.
func IsBentonNewInventoryURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || strings.TrimSuffix(u.EscapedPath(), "/") != "/cars/new-inventory" {
		return false
	}
	host := strings.ToLower(u.Host)
	switch u.Scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	default:
		return false
	}
	if host != "bentonnissan.com" && host != "www.bentonnissan.com" {
		return false
	}
	params, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for key := range params {
		if !strings.HasPrefix(key, "utm_") && key != "gclid" && key != "fbclid" {
			return false
		}
	}
	return true
}

// InventoryListingURL maps old assignments to their inventory pages. Leave
// explicit searches and filters alone, even on the same dealer's website.
func InventoryListingURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return raw
	}
	for key := range u.Query() {
		if !strings.HasPrefix(key, "utm_") {
			return raw
		}
	}
	switch strings.ToLower(u.Host) + strings.TrimSuffix(u.EscapedPath(), "/") {
	case "www.saiautosale.com/cars-for-sale":
		return "https://www.saiautosale.com/inventory?clearall=1"
	case "www.cactusjacksauto.com/locations/mesa":
		return "https://www.cactusjacksauto.com/inventory/?location=cactus-jacks-auto-mesa"
	case "choiceautout.com":
		return "https://choiceautout.com/listing/"
	case "www.ultimatepowersportsaz.com":
		return "https://www.ultimatepowersportsaz.com/?showall=true"
	case "www.northshoreag.com":
		return "https://www.northshoreag.com/chattanooga-inventory.aspx"
	}
	return raw
}

type ListPageConfig struct {
	VINSelector     string           `yaml:"vinSelector,omitempty" json:"vinSelector,omitempty"`
	WaitSelectors   []string         `yaml:"waitSelectors" json:"waitSelectors"`
	CardSelector    string           `yaml:"cardSelector" json:"cardSelector"`
	TitleSelector   string           `yaml:"titleSelector" json:"titleSelector"`
	URLSelector     string           `yaml:"urlSelector" json:"urlSelector"`
	StockSelector   string           `yaml:"stockSelector" json:"stockSelector"`
	PriceSelector   string           `yaml:"priceSelector" json:"priceSelector"`
	MileageSelector string           `yaml:"mileageSelector" json:"mileageSelector"`
	ImageSelector   string           `yaml:"imageSelector" json:"imageSelector"`
	TotalSelector   string           `yaml:"totalSelector" json:"totalSelector"`
	MaxItems        int              `yaml:"maxItems,omitempty" json:"maxItems,omitempty"`
	Pagination      PaginationConfig `yaml:"pagination" json:"pagination"`
}

type PaginationConfig struct {
	Type              string `yaml:"type" json:"type"`
	NextSelector      string `yaml:"nextSelector" json:"nextSelector"`
	LoadMoreSelector  string `yaml:"loadMoreSelector" json:"loadMoreSelector"`
	MaxPages          int    `yaml:"maxPages" json:"maxPages"`
	InfiniteScroll    bool   `yaml:"infiniteScroll" json:"infiniteScroll"`
	ScrollMaxAttempts int    `yaml:"scrollMaxAttempts" json:"scrollMaxAttempts"`
	ClickMaxAttempts  int    `yaml:"clickMaxAttempts" json:"clickMaxAttempts"`
	ModeHint          string `yaml:"modeHint,omitempty" json:"modeHint,omitempty"`
}

type DetailPageConfig struct {
	ImageSelectors []string `yaml:"imageSelectors" json:"imageSelectors"`
	VINSelector    string   `yaml:"vinSelector" json:"vinSelector"`
	StockSelector  string   `yaml:"stockSelector" json:"stockSelector"`
	// Skip opts a site out of detail fetching, which is otherwise always on.
	// The selectors above only refine it — the generic label heuristics in
	// fillCommonVehicleFields recover VIN, stock, mileage and specs without them.
	// Set this for sites where one request per vehicle is too costly or where the
	// detail pages are behind protection the list page is not.
	Skip bool `yaml:"skip,omitempty" json:"skip,omitempty"`
}

type RegexConfig struct {
	Stock []string `yaml:"stock" json:"stock"`
	VIN   []string `yaml:"vin" json:"vin"`
}

type DiscoveryMetadata struct {
	Confidence   float64  `yaml:"confidence,omitempty" json:"confidence,omitempty"`
	Notes        string   `yaml:"notes,omitempty" json:"notes,omitempty"`
	TotalHints   []string `yaml:"totalHints,omitempty" json:"totalHints,omitempty"`
	PagingHints  []string `yaml:"pagingHints,omitempty" json:"pagingHints,omitempty"`
	DiscoveredAt string   `yaml:"discoveredAt,omitempty" json:"discoveredAt,omitempty"`
}

type Loader struct {
	Dir   string
	cache *siteCache
}

type siteCache struct {
	mu sync.RWMutex
	m  map[string]SiteConfig
}

func NewLoader(dir string) Loader {
	return Loader{Dir: dir, cache: &siteCache{m: map[string]SiteConfig{}}}
}

func (l Loader) LoadByName(name string) (SiteConfig, error) {
	// YAML templates are operator-managed and may be repaired while the service
	// is running. Prefer the current file on every resolution so an old in-memory
	// discovery result cannot hide an updated permanent template.
	if l.Dir != "" && strings.TrimSpace(name) != "" {
		for _, ext := range []string{".yaml", ".yml"} {
			path := filepath.Join(l.Dir, encodeCacheFilename(name)+ext)
			if cfg, err := l.LoadByPath(path); err == nil {
				l.Cache(name, cfg)
				return cfg, nil
			} else if !os.IsNotExist(err) {
				// Preserve a previously valid in-memory template during an atomic
				// editor write or temporary malformed-file window.
				break
			}
		}
	}
	if l.cache != nil {
		l.cache.mu.RLock()
		cfg, ok := l.cache.m[name]
		l.cache.mu.RUnlock()
		if ok {
			return cfg, nil
		}
	}
	return SiteConfig{}, fmt.Errorf("site config not cached: %s", name)
}

func (l Loader) WarmCache() (int, error) {
	if l.cache == nil || l.Dir == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	loaded := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		cfg, err := l.LoadByPath(filepath.Join(l.Dir, name))
		if err != nil {
			continue
		}
		key := decodeCacheFilename(strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml"))
		l.Cache(key, cfg)
		loaded++
	}
	return loaded, nil
}

func (l Loader) LoadByPath(path string) (SiteConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return SiteConfig{}, err
	}
	var cfg SiteConfig
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return SiteConfig{}, err
	}
	if cfg.ListPage.CardSelector == "" && cfg.CarsCommerce == nil {
		return SiteConfig{}, fmt.Errorf("invalid site config: missing cardSelector")
	}
	if cfg.ListPage.Pagination.ScrollMaxAttempts == 0 {
		cfg.ListPage.Pagination.ScrollMaxAttempts = 8
	}
	if cfg.ListPage.Pagination.ClickMaxAttempts == 0 {
		cfg.ListPage.Pagination.ClickMaxAttempts = 20
	}
	return cfg, nil
}

func (l Loader) Cache(name string, cfg SiteConfig) {
	if l.cache == nil {
		return
	}
	if cfg.Name == "" {
		cfg.Name = name
	}
	l.cache.mu.Lock()
	l.cache.m[name] = cfg
	l.cache.mu.Unlock()
}

func (l Loader) SaveByName(name string, cfg SiteConfig) error {
	if l.Dir == "" {
		return nil
	}
	if err := os.MkdirAll(l.Dir, 0o755); err != nil {
		return err
	}
	p := filepath.Join(l.Dir, encodeCacheFilename(name)+".yaml")
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		return err
	}
	l.Cache(name, cfg)
	return nil
}

func (l Loader) DeleteByName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if l.cache != nil {
		l.cache.mu.Lock()
		delete(l.cache.m, name)
		l.cache.mu.Unlock()
	}
	if l.Dir == "" {
		return nil
	}
	p := filepath.Join(l.Dir, encodeCacheFilename(name)+".yaml")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (l Loader) ClearCacheFiles() error {
	if l.cache != nil {
		l.cache.mu.Lock()
		l.cache.m = map[string]SiteConfig{}
		l.cache.mu.Unlock()
	}
	if l.Dir == "" {
		return nil
	}
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		if err := os.Remove(filepath.Join(l.Dir, e.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func encodeCacheFilename(key string) string {
	key = strings.TrimSpace(key)
	if strings.HasPrefix(key, "url::") {
		enc := base64.RawURLEncoding.EncodeToString([]byte(key))
		return "urlkey_" + enc
	}
	return key
}

func decodeCacheFilename(name string) string {
	if strings.HasPrefix(name, "urlkey_") {
		raw := strings.TrimPrefix(name, "urlkey_")
		b, err := base64.RawURLEncoding.DecodeString(raw)
		if err == nil {
			return string(b)
		}
	}
	return name
}

// IsCarvinATXInventoryURL limits the public API adapter to the dealer's inventory page.
func IsCarvinATXInventoryURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return (host == "carvinatx.com" || host == "www.carvinatx.com") && strings.TrimRight(u.Path, "/") == "/inventory"
}

func IsRedRockNewInventory(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Host, "redrocknissan.com") &&
		strings.TrimSuffix(u.Path, "/") == "/cars/new-vehicles" && u.RawQuery == ""
}
