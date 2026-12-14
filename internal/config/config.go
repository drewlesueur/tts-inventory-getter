package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// DefaultCacheOnlyURLs are protected inventory sources refreshed by the local
// hybrid worker and served from the cloud's URL-keyed cache.
var DefaultCacheOnlyURLs = []string{
	"https://www.jjsadobeauto.com/cars-for-sale",
	"https://www.saiautosale.com/cars-for-sale",
	"https://www.sandiegoautosolutions.com/cars-for-sale",
	"https://www.signatureautoutah.com/inventory/",
	"https://www.snbmotors.com/cars-for-sale",
	"https://www.usedvwaudi.com/search-used-cars-near-phoenix",
	// Team Velocity landing page; served from cache, refreshed by the local
	// worker (the expander in teamvelocity.go handles the local live scrape).
	"https://www.nelsonmazdacoolsprings.com/inventory",
	// DealerCenter behind Cloudflare; blocks non-US and datacenter IPs, so the
	// cloud can never scrape it live — local Brave+VPN worker refreshes it.
	"https://www.postfallsmotors.com/inventory",
	// DealerOn Cosmos SPA; needs the dealeron.go expander + working curl_cffi,
	// which the deployed cloud binary lacks — refreshed by the local worker.
	"https://www.markmillersubarusouthtowne.com/new-inventory",
	// DealerCenter behind Cloudflare (US-only firewall, datacenter IPs blocked);
	// cloud can never scrape it live — local Brave+VPN worker refreshes it.
	"https://www.automotiveambitions.com/inventory",
	// CarsForSale Blazor theme behind DataDome; needs the local residential-IP
	// Brave path (no VPN).
	"https://www.maxummotorsaz.com/cars-for-sale",
	// Dealer.com. Unprotected, but a cloud live scrape takes 420s and fails every
	// detail fetch, vs 6s locally — cache-only until the cloud is fixed.
	"https://www.babbittford.com/all-inventory/index.htm",
	// iMotor. The cloud lacks the card/__NEXT_DATA__ dedupe fix, so a live scrape
	// there returns every truck twice (63 for a 32-truck lot).
	"https://christensentrucksales.com/inventory",
	// Dealr. Unprotected, but its pager has no hrefs — without the ?page=N
	// synthesizer the cloud would cache page 1 only (50 of 251).
	"https://www.utahusedcarfactory.com/inventory",
	// DealerCarSearch (i10r theme). Unprotected and cloud-reachable, but the
	// cloud has no config for it and its python layer is down.
	"https://www.gbautosales.com/inventory",
	// RV dealer (theme-builder). Unprotected; cache-only until the cloud has
	// this config, without which it would extract nothing useful.
	"https://www.bobbycombsrvcenter.com/inventory",
	// DealerSync. Unprotected, but the cloud has no config and would pick up the
	// Handlebars template cards instead of the 15 real ones.
	"https://www.dnkselect.com/pre-owned-cars",
	// CarsForSale classic theme behind DataDome; needs the local bot-protection
	// chain (Brave/Camoufox).
	"https://www.statestreettruckstop.com/cars-for-sale",
}

// splitAndTrim splits a comma-separated env value into trimmed non-empty parts.
func splitAndTrim(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type Config struct {
	NHTSADiagnosticsDir        string
	Port                       string
	ListenHost                 string
	ServiceKey                 string
	HMACSecret                 string
	EnableHMAC                 bool
	RequestBodyLimitMB         int64
	RateLimitRPS               int
	RateLimitBurst             int
	SQLitePath                 string
	SiteConfigsDir             string
	DefaultRunTimeoutSec       int
	Concurrency                int
	ScrapeMaxAttempts          int
	ScrapeRetryBackoffSec      int
	HTTPFetchTimeoutSec        int
	EnableDailyUpsertCron      bool
	DailyUpsertCronSpec        string
	EnableWeeklyUpsertCron     bool
	WeeklyUpsertCronSpec       string
	EnableIdempotencyClearCron bool
	IdempotencyClearCronSpec   string
	InventoryAPIBaseURL        string
	ErrorLogPath               string
	Headless                   bool
	AllowMainDBWrite           bool
	EnableCodexDiscovery       bool
	OpenAIAPIKey               string
	OpenAIModel                string
	PlaywrightCommand          string
	DefaultMaxPages            int
	DefaultMaxScrollAttempts   int
	DefaultMaxLoadMoreClicks   int
	DefaultMaxItems            int
	DataDomeCookie             string
	ScraperProxy               string
	PythonBin                  string
	FetchScriptPath            string
	DetailScriptPath           string
	DetailMaxPages             int
	CacheOnlyURLs              []string
}

func Load() (Config, error) {
	viper.SetConfigFile(".env")
	viper.SetConfigType("env")
	viper.AutomaticEnv()
	_ = viper.ReadInConfig()
	setDefaults()

	cfg := Config{
		NHTSADiagnosticsDir:        viper.GetString("NHTSA_DIAGNOSTICS_DIR"),
		Port:                       viper.GetString("PORT"),
		ListenHost:                 viper.GetString("LISTEN_HOST"),
		ServiceKey:                 viper.GetString("SERVICE_KEY"),
		HMACSecret:                 viper.GetString("HMAC_SECRET"),
		EnableHMAC:                 viper.GetBool("ENABLE_HMAC"),
		RequestBodyLimitMB:         viper.GetInt64("REQUEST_BODY_LIMIT_MB"),
		RateLimitRPS:               viper.GetInt("RATE_LIMIT_RPS"),
		RateLimitBurst:             viper.GetInt("RATE_LIMIT_BURST"),
		SQLitePath:                 viper.GetString("SQLITE_PATH"),
		SiteConfigsDir:             viper.GetString("SITE_CONFIGS_DIR"),
		DefaultRunTimeoutSec:       viper.GetInt("DEFAULT_RUN_TIMEOUT_SEC"),
		Concurrency:                viper.GetInt("SCRAPE_CONCURRENCY"),
		ScrapeMaxAttempts:          viper.GetInt("SCRAPE_MAX_ATTEMPTS"),
		ScrapeRetryBackoffSec:      viper.GetInt("SCRAPE_RETRY_BACKOFF_SEC"),
		HTTPFetchTimeoutSec:        viper.GetInt("HTTP_FETCH_TIMEOUT_SEC"),
		EnableDailyUpsertCron:      viper.GetBool("ENABLE_DAILY_UPSERT_CRON"),
		DailyUpsertCronSpec:        viper.GetString("DAILY_UPSERT_CRON_SPEC"),
		EnableWeeklyUpsertCron:     viper.GetBool("ENABLE_WEEKLY_UPSERT_CRON"),
		WeeklyUpsertCronSpec:       viper.GetString("WEEKLY_UPSERT_CRON_SPEC"),
		EnableIdempotencyClearCron: viper.GetBool("ENABLE_IDEMPOTENCY_CLEAR_CRON"),
		IdempotencyClearCronSpec:   viper.GetString("IDEMPOTENCY_CLEAR_CRON_SPEC"),
		InventoryAPIBaseURL:        viper.GetString("INVENTORY_API_BASE_URL"),
		ErrorLogPath:               viper.GetString("ERROR_LOG_PATH"),
		Headless:                   viper.GetBool("CHROME_HEADLESS"),
		AllowMainDBWrite:           viper.GetBool("ALLOW_MAIN_DB_WRITE"),
		EnableCodexDiscovery:       viper.GetBool("ENABLE_CODEX_DISCOVERY"),
		OpenAIAPIKey:               viper.GetString("OPENAI_API_KEY"),
		OpenAIModel:                viper.GetString("OPENAI_MODEL"),
		PlaywrightCommand:          viper.GetString("PLAYWRIGHT_COMMAND"),
		DefaultMaxPages:            viper.GetInt("DEFAULT_MAX_PAGES"),
		DefaultMaxScrollAttempts:   viper.GetInt("DEFAULT_MAX_SCROLL_ATTEMPTS"),
		DefaultMaxLoadMoreClicks:   viper.GetInt("DEFAULT_MAX_LOAD_MORE_CLICKS"),
		DefaultMaxItems:            viper.GetInt("DEFAULT_MAX_ITEMS"),
		DataDomeCookie:             viper.GetString("DATADOME_COOKIE"),
		ScraperProxy:               viper.GetString("SCRAPER_PROXY"),
		PythonBin:                  viper.GetString("PYTHON_BIN"),
		FetchScriptPath:            viper.GetString("FETCH_SCRIPT_PATH"),
		DetailScriptPath:           viper.GetString("DETAIL_SCRIPT_PATH"),
		DetailMaxPages:             viper.GetInt("DETAIL_MAX_PAGES"),
		CacheOnlyURLs:              splitAndTrim(viper.GetString("CACHE_ONLY_URLS")),
	}
	if cfg.ServiceKey == "" {
		return Config{}, fmt.Errorf("SERVICE_KEY is required")
	}
	if cfg.SQLitePath == "" {
		return Config{}, fmt.Errorf("SQLITE_PATH is required")
	}
	if cfg.EnableCodexDiscovery && cfg.OpenAIAPIKey == "" {
		return Config{}, fmt.Errorf("OPENAI_API_KEY is required when ENABLE_CODEX_DISCOVERY=true")
	}
	return cfg, nil
}

func (c Config) DefaultRunTimeout() time.Duration {
	return time.Duration(c.DefaultRunTimeoutSec) * time.Second
}

func setDefaults() {
	viper.SetDefault("PORT", "8080")
	viper.SetDefault("LISTEN_HOST", "127.0.0.1")
	viper.SetDefault("NHTSA_DIAGNOSTICS_DIR", "data/nhtsa-diagnostics")
	viper.SetDefault("REQUEST_BODY_LIMIT_MB", 2)
	viper.SetDefault("RATE_LIMIT_RPS", 5)
	viper.SetDefault("RATE_LIMIT_BURST", 10)
	viper.SetDefault("SQLITE_PATH", "data/scraper_results.db")
	viper.SetDefault("SITE_CONFIGS_DIR", "configs/sites")
	viper.SetDefault("DEFAULT_RUN_TIMEOUT_SEC", 600)
	viper.SetDefault("SCRAPE_CONCURRENCY", 4)
	viper.SetDefault("SCRAPE_MAX_ATTEMPTS", 3)
	viper.SetDefault("SCRAPE_RETRY_BACKOFF_SEC", 2)
	viper.SetDefault("HTTP_FETCH_TIMEOUT_SEC", 25)
	viper.SetDefault("ENABLE_DAILY_UPSERT_CRON", false)
	viper.SetDefault("DAILY_UPSERT_CRON_SPEC", "@daily")
	viper.SetDefault("ENABLE_WEEKLY_UPSERT_CRON", false)
	viper.SetDefault("WEEKLY_UPSERT_CRON_SPEC", "0 0 2 * * 0")
	viper.SetDefault("ENABLE_IDEMPOTENCY_CLEAR_CRON", false)
	viper.SetDefault("IDEMPOTENCY_CLEAR_CRON_SPEC", "@daily")
	viper.SetDefault("INVENTORY_API_BASE_URL", "http://localhost")
	viper.SetDefault("ERROR_LOG_PATH", "data/errors.log")
	viper.SetDefault("CHROME_HEADLESS", true)
	viper.SetDefault("ALLOW_MAIN_DB_WRITE", false)
	viper.SetDefault("ENABLE_CODEX_DISCOVERY", false)
	viper.SetDefault("OPENAI_MODEL", "gpt-4.1-mini")
	viper.SetDefault("PLAYWRIGHT_COMMAND", `node -e 'const { chromium } = require("playwright"); (async () => { const browser = await chromium.launch({ headless: true }); const page = await browser.newPage(); await page.goto(process.argv[1], { waitUntil: "networkidle" }); await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight)); await new Promise(r => setTimeout(r, 900)); process.stdout.write(await page.content()); await browser.close(); })().catch((e) => { console.error(e); process.exit(1); });'`)
	viper.SetDefault("PYTHON_BIN", "")
	viper.SetDefault("FETCH_SCRIPT_PATH", "scripts/fetch_page.py")
	viper.SetDefault("DETAIL_SCRIPT_PATH", "scripts/fetch_details.py")
	// A dealer SRP routinely runs past 150 vehicles, and anything past this cap
	// comes back with no stock number or VIN, so keep it well above real
	// inventory sizes rather than at a value normal runs trip over.
	viper.SetDefault("DETAIL_MAX_PAGES", 1000)
	viper.SetDefault("DEFAULT_MAX_PAGES", 20)
	viper.SetDefault("DEFAULT_MAX_SCROLL_ATTEMPTS", 8)
	viper.SetDefault("DEFAULT_MAX_LOAD_MORE_CLICKS", 20)
	viper.SetDefault("DEFAULT_MAX_ITEMS", 0)
	viper.SetDefault("CACHE_ONLY_URLS", strings.Join(DefaultCacheOnlyURLs, ","))
}
