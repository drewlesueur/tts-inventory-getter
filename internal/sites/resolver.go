package sites

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"go.uber.org/zap"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
    "github.com/drewlesueur/tts-inventory-getter/internal/model"
    "github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/drewlesueur/tts-inventory-getter/internal/discovery"
)

type Renderer interface {
	Render(ctx context.Context, url string, site config.SiteConfig) (string, error)
}

type Fetcher interface {
	Fetch(ctx context.Context, url string) (string, error)
}

// The old selector-only templates cannot establish a complete snapshot.
// Check before discovery or cache lookup, including during a staged rollout.
func ValidateListingTemplate(key string, site config.SiteConfig) error {
	switch key {
	case "url::fiuzamotors.com/newandusedcars":
		if !site.DealerCarSearchGrid {
			return fmt.Errorf("Fiuza Motors requires the DealerCarSearch grid template")
		}
	case "url::bentonnissan.com/cars/new-inventory":
		if site.MotiveSearchKey == "" {
			return fmt.Errorf("Benton Nissan requires the Motive search template")
		}
	}
	return nil
}

type Resolver struct {
	Loader   config.Loader
	Discover *discovery.Client
	Browser  Renderer
	Fetcher  Fetcher
	Logger   *zap.Logger
}

func (r Resolver) Resolve(ctx context.Context, dealershipID, sourceURL string) (siteResult config.SiteConfig, resolveErr error) {
    defer func(){
        message:="selected="+siteResult.Name
        if resolveErr!=nil { message=resolveErr.Error() }
        scrape.RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"configuration_resolution",URL:sourceURL,Message:message})
    }()
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" {
		return config.SiteConfig{}, fmt.Errorf("sourceUrl is required")
	}
	if _, frankman := scrape.FrankmanInventoryScope(sourceURL); frankman {
		return config.SiteConfig{Name: "frankman", BaseURL: sourceURL}, nil
	}
	if host := scrape.ServerListingHost(sourceURL); host != "" {
		return config.SiteConfig{Name: host, BaseURL: sourceURL}, nil
	}
	// Carvin's listing API and WordPress metadata supply authoritative identities;
	// DOM discovery picks up trade-in links and misses the stock numbers.
	if config.IsCarvinATXInventoryURL(sourceURL) {
		return config.SiteConfig{Name: "carvinatx", BaseURL: sourceURL}, nil
	}
	urlKey := cacheKeyForSourceURL(sourceURL)
	site, loadErr := InventoryTemplate(r.Loader, sourceURL)
	if err := ValidateListingTemplate(urlKey, site); err != nil {
		return config.SiteConfig{}, err
	}
	if loadErr == nil {
		// URL keys normally ignore query strings and ports. An explicit
		// filter must never resolve to Benton's full new-vehicle search.
		if site.MotiveSearchKey != "" && !config.IsBentonNewInventoryURL(sourceURL) {
			return config.SiteConfig{}, fmt.Errorf("expected the unfiltered Benton Nissan new inventory URL")
		}
		// A persisted site template is user-managed configuration, not transient
		// discovery output. Keep using it until it is explicitly updated/deleted.
		return site, nil
	}
	if r.Discover == nil {
		return config.SiteConfig{}, fmt.Errorf("site config not cached for url=%s and Codex discovery disabled", sourceURL)
	}
	var html string
	if r.Browser != nil {
		if h, err := safeRender(ctx, r.Browser, sourceURL); err == nil {
			html = h
		} else {
            scrape.RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"discovery_render",URL:sourceURL,Message:err.Error()})
        }
	}
	if html == "" {
		if r.Fetcher == nil {
			return config.SiteConfig{}, fmt.Errorf("no fetcher available for discovery")
		}
		h, err := r.Fetcher.Fetch(ctx, sourceURL)
		if err != nil {
			return config.SiteConfig{}, fmt.Errorf("discovery fetch failed: %w", err)
		}
		html = h
	}
	proposed, err := r.Discover.Discover(ctx, sourceURL, html)
	if err != nil {
		return config.SiteConfig{}, fmt.Errorf("discovery failed: %w", err)
	}
	if proposed.Name == "" {
		proposed.Name = urlKey
	}
	r.Loader.Cache(urlKey, proposed)
	if err := r.Loader.SaveByName(urlKey, proposed); err != nil {
        scrape.RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"configuration_save",URL:sourceURL,Message:err.Error()})
        if r.Logger != nil { r.Logger.Warn("failed to persist url-keyed site config", zap.String("urlKey", urlKey), zap.Error(err)) }
    }
	if r.Logger != nil {
		proposedJSON, _ := json.MarshalIndent(proposed, "", "  ")
		r.Logger.Info("site config discovered and cached",
			zap.String("dealershipId", dealershipID),
			zap.String("urlKey", urlKey),
			zap.String("sourceURL", sourceURL),
			zap.ByteString("proposedConfig", proposedJSON),
		)
	}
	return proposed, nil
}

func safeRender(ctx context.Context, browser Renderer, sourceURL string) (html string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("browser render panic: %v", rec)
		}
	}()
	return browser.Render(ctx, sourceURL, config.SiteConfig{})
}

func cacheKeyForSourceURL(sourceURL string) string {
	if config.IsBentonNewInventoryURL(sourceURL) {
		sourceURL = config.BentonNewInventory
	}
	u, err := url.Parse(config.InventoryListingURL(sourceURL))
	if err != nil || u.Host == "" {
		return "url::" + strings.ToLower(strings.TrimSpace(sourceURL))
	}
	host := strings.ToLower(u.Hostname())
	path := strings.Trim(strings.ToLower(u.EscapedPath()), "/")
	// The Mesa template is location-specific. Other lots share /inventory/.
	if host == "www.cactusjacksauto.com" && path == "inventory" && u.Query().Get("location") == "cactus-jacks-auto-mesa" {
		path = "locations/mesa"
	}
	if path == "" {
		path = "_root"
	}
	return "url::" + host + "/" + path
}

func CacheKeyForSourceURL(sourceURL string) string {
	return cacheKeyForSourceURL(sourceURL)
}

// Resolve these listings before consulting persisted discovery. The old
// templates select navigation lists and can also affect cache routing.
func InventoryTemplate(loader config.Loader, source string) (config.SiteConfig, error) {
	if config.IsRedRockNewInventory(source) {
		return config.SiteConfig{Name: "redrocknissan", BaseURL: source}, nil
	}
	key := CacheKeyForSourceURL(source)
	if strings.TrimSuffix(source, "/") == "https://crsamerica.com/inventory" {
		site := config.SiteConfig{Name: config.CRSSite, BaseURL: source}
		site.ListPage = config.ListPageConfig{
			CardSelector: ".i08r-invBox", TitleSelector: ".i08r_vehicleTitle",
			URLSelector: ".i08r_vehicleTitle a[href^='/vdp/']",
			VINSelector: ".i08r_optVin", StockSelector: ".i08r_optStock",
			PriceSelector: ".i08r_priceWrap .price-2", MileageSelector: ".i08r_optMileage",
			ImageSelector: "img.i08r_mainImg", TotalSelector: ".pager-summary",
		}
		site.DetailPage.Skip = true
		return site, nil
	}
	return loader.LoadByName(key)
}
