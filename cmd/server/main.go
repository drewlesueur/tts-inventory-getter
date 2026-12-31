package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/drewlesueur/tts-inventory-getter/internal/api"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/discovery"
	"github.com/drewlesueur/tts-inventory-getter/internal/inventoryapi"
	"github.com/drewlesueur/tts-inventory-getter/internal/metrics"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/drewlesueur/tts-inventory-getter/internal/sites"
	"github.com/drewlesueur/tts-inventory-getter/internal/store"
)

func main() {
	bootLogger, _ := zap.NewProduction()
	cfg, err := config.Load()
	if err != nil {
		bootLogger.Fatal("config load failed", zap.Error(err))
	}
	logger, errLogClose, err := newLogger(cfg.ErrorLogPath)
	if err != nil {
		bootLogger.Fatal("logger init failed", zap.Error(err))
	}
	_ = bootLogger.Sync()
	defer logger.Sync()
	defer errLogClose()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	resultStore, err := store.NewSQLiteResultStore(cfg.SQLitePath)
	if err != nil {
		logger.Fatal("sqlite open failed", zap.Error(err))
	}
	defer resultStore.Close()

	cookieStore := scrape.NewCookieStore(nil)
	cookieStore.PersistPath = "data/cookies.json"
	if cfg.DataDomeCookie != "" {
		_ = cookieStore.Set("datadome", cfg.DataDomeCookie)
	}
	// Persist file takes precedence over .env — API updates survive restarts.
	if err := cookieStore.LoadPersisted(); err != nil {
		logger.Warn("cookie store load failed", zap.Error(err))
	}
	if cookieStore.Len() > 0 {
		logger.Info("DataDome cookie ready", zap.Int("cookies", cookieStore.Len()))
	}

	httpFetcher := scrape.NewHTTPFetcherWithTimeout(time.Duration(cfg.HTTPFetchTimeoutSec) * time.Second)
	httpFetcher.CookieStore = cookieStore
	if cfg.ScraperProxy != "" {
		httpFetcher.ProxyURL = cfg.ScraperProxy
		logger.Info("scraper proxy configured")
	}
	rodBrowser, cancelRod := scrape.NewRodBrowser(cfg.Headless)
	defer cancelRod()
	playwrightBrowser := scrape.NewPlaywrightBrowser(cfg.PlaywrightCommand)

	var activeFetcher scrape.Fetcher = httpFetcher
	var batchDetailFetcher *scrape.BatchDetailFetcher
	if cfg.FetchScriptPath != "" {
		if _, statErr := os.Stat(cfg.FetchScriptPath); statErr == nil {
			cf := scrape.NewCurlFetcher(cfg.FetchScriptPath, cfg.PythonBin, cookieStore)
			cf.Fallback = httpFetcher // plain HTTP fallback for non-DataDome sites / python misconfig
			activeFetcher = cf
			logger.Info("curl_cffi fetcher enabled", zap.String("script", cfg.FetchScriptPath), zap.String("python", cf.PythonBin))
		}
	}
	if cfg.DetailScriptPath != "" {
		if _, statErr := os.Stat(cfg.DetailScriptPath); statErr == nil {
			imgSizes := scrape.NewImageSizeCache()
			batchDetailFetcher = scrape.NewBatchDetailFetcher(cfg.DetailScriptPath, cfg.PythonBin, imgSizes, cookieStore)
			batchDetailFetcher.MaxPages = cfg.DetailMaxPages
			logger.Info("batch detail fetcher enabled", zap.String("script", cfg.DetailScriptPath), zap.String("python", batchDetailFetcher.PythonBin), zap.Int("maxPages", cfg.DetailMaxPages))
		}
	}

	imageSizes := scrape.NewImageSizeCache()
	var northshoreBrowser scrape.Browser
	if cfg.NorthshoreChromeBin != "" {
		browser, closeBrowser := scrape.NewChromeBrowserWithPath(cfg.Headless, cfg.NorthshoreChromeBin)
		defer closeBrowser()
		northshoreBrowser = browser
	}
	scraper := scrape.Service{
		Browser:            playwrightBrowser,
		AltBrowser:         rodBrowser,
		NorthshoreBrowser:  northshoreBrowser,
		Fetcher:            activeFetcher,
		DetailFetcher:      scrape.HTMLDetailFetcher{Fetcher: activeFetcher, Browser: rodBrowser, ImageSizes: imageSizes},
		BatchDetailFetcher: batchDetailFetcher,
		Extractors:         []scrape.Extractor{scrape.LoopHTMLExtractor{}, scrape.DOMExtractor{}, scrape.NextDataExtractor{}, scrape.RegexExtractor{}},
		Concurrency:        cfg.Concurrency,
		AIEnricher:         &scrape.AIEnricher{APIKey: cfg.OpenAIAPIKey, Model: cfg.OpenAIModel},
		Logger:             logger,
		DefaultCookies:     cookieStore,
	}

	m := metrics.New()
	var discoverClient *discovery.Client
	if cfg.EnableCodexDiscovery {
		discoverClient = &discovery.Client{APIKey: cfg.OpenAIAPIKey, Model: cfg.OpenAIModel}
	}
	siteLoader := config.NewLoader(cfg.SiteConfigsDir)
	if n, werr := siteLoader.WarmCache(); werr != nil {
		logger.Warn("site config warmup failed", zap.Error(werr))
	} else if n > 0 {
		logger.Info("site config cache warmed", zap.Int("count", n))
	}
	invClient := &inventoryapi.Client{BaseURL: cfg.InventoryAPIBaseURL, ServiceKey: cfg.ServiceKey}
	s := api.NewServer(cfg, logger, scraper, siteLoader, resultStore, m, discoverClient, invClient, cookieStore)
	s.SetDailyUpsertJob(func() {
		runDailyUpsert(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient)
	})
	stopNHTSA, err := s.StartNHTSA(ctx)
	if err != nil {
		logger.Fatal("NHTSA worker init failed", zap.Error(err))
	}
	defer stopNHTSA()
	router := s.Router()
	httpServer := &http.Server{Addr: net.JoinHostPort(cfg.ListenHost, cfg.Port), Handler: router}

	var dailyCronRunner, weeklyCronRunner, idempotencyCronRunner *scrape.CronRunner
	if cfg.EnableDailyUpsertCron {
		dailyCronRunner, err = scrape.StartCron(logger, cfg.DailyUpsertCronSpec, func() {
			runDailyUpsert(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient)
		})
		if err != nil {
			logger.Fatal("daily upsert cron start failed", zap.Error(err))
		}
	}
	if cfg.EnableWeeklyUpsertCron {
		weeklyCronRunner, err = scrape.StartCron(logger, cfg.WeeklyUpsertCronSpec, func() {
			runWeeklyUpsert(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient)
		})
		if err != nil {
			logger.Fatal("weekly upsert cron start failed", zap.Error(err))
		}
	}
	if cfg.EnableIdempotencyClearCron {
		idempotencyCronRunner, err = scrape.StartCron(logger, cfg.IdempotencyClearCronSpec, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := resultStore.ClearIdempotency(ctx); err != nil {
				logger.Error("idempotency clear failed", zap.Error(err))
				return
			}
			logger.Info("idempotency mapping cleared")
		})
		if err != nil {
			logger.Fatal("idempotency cron start failed", zap.Error(err))
		}
	}

	go func() {
		logger.Info("server starting", zap.String("port", cfg.Port))
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Fatal("server exited unexpectedly", zap.Error(err))
		}
	}()

	<-ctx.Done()
	if dailyCronRunner != nil {
		dailyCronRunner.Stop(context.Background())
	}
	if weeklyCronRunner != nil {
		weeklyCronRunner.Stop(context.Background())
	}
	if idempotencyCronRunner != nil {
		idempotencyCronRunner.Stop(context.Background())
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	logger.Info("server stopped gracefully")
}

type scrapedPage struct {
	observedAt time.Time
	frankmanValidUntil time.Time
	page  inventoryapi.PageEntry
	items []model.InventoryItem
    resultID string
    diagnostics *scrape.Diagnostics
}

func scrapeAllPages(logger *zap.Logger, cfg config.Config, scraper scrape.Service, siteLoader config.Loader, discoverClient *discovery.Client, resultStore store.ResultStore, invClient *inventoryapi.Client, jobName, scheduleType string, pages []inventoryapi.PageEntry) []scrapedPage {
	if pages == nil {
		var err error
		pages, err = listInventoryPages(logger, invClient, jobName)
		if err != nil {
			return nil
		}
	}
	eligible := make([]inventoryapi.PageEntry, 0, len(pages))
	for _, p := range pages {
		if pageMatchesSchedule(p, scheduleType) {
			eligible = append(eligible, p)
		}
	}
	logger.Info("scrape job starting", zap.String("job", jobName), zap.String("schedule", scheduleType), zap.Int("pages", len(eligible)))

	// URLs that must never be live-scraped on the cloud (e.g. DataDome-blocked
	// from this IP) — served from the cache that a local scraper syncs in.
	cacheOnly := make(map[string]struct{}, len(cfg.CacheOnlyURLs))
	for _, u := range cfg.CacheOnlyURLs {
		cacheOnly[store.NormalizeURLKey(u)] = struct{}{}
	}

	out := make([]scrapedPage, 0, len(eligible))
	for _, p := range eligible {
		if p.FTPSyncEnabled() {
			syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Minute)
			if err := invClient.SyncAccountInventorySources(syncCtx, p.AccountID); err != nil {
				logger.Error("inventory source sync failed", zap.String("job", jobName), zap.String("accountID", p.AccountID), zap.Error(err))
			} else {
				logger.Info("inventory source synced", zap.String("job", jobName), zap.String("accountID", p.AccountID))
			}
			syncCancel()
		}
		if !p.ScrapeSyncEnabled() {
			continue
		}
		if p.DealershipID == "" || p.URL == "" {
			logger.Warn("skipping invalid page entry", zap.String("job", jobName), zap.Any("entry", p))
			continue
		}

		if _, frankman := scrape.FrankmanInventoryScope(p.URL); frankman && p.PullScheduledFrankman && cfg.ServiceKey == "replace-with-strong-key" {
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			err := invClient.PullScheduledFrankman(ctx, p)
			cancel()
			if err != nil {
				logger.Error("scheduled Frankman inventory pull failed", zap.String("job", jobName), zap.Error(err))
			}
			continue
		}

		key := sites.CacheKeyForSourceURL(p.URL)
		template, _ := sites.InventoryTemplate(siteLoader, p.URL)
		templateErr := sites.ValidateListingTemplate(key, template)
		_, useCache := cacheOnly[store.NormalizeURLKey(p.URL)]
		if templateErr == nil && template.VerifiesListing() && p.ReconcileScheduledInventory && !useCache {
			// TapToSign records both phases and rechecks the configured source.
			// Never fall back to an unchecked upsert after a failed verification.
			ctx, cancel := context.WithTimeout(context.Background(), 11*time.Minute)
			total, removed, err := invClient.ReconcileScheduledInventory(ctx, p.AccountID, p.DealershipID)
			cancel()
			if err != nil {
				logger.Error("Scheduled inventory reconciliation failed", zap.String("dealershipId", p.DealershipID), zap.Error(err))
			} else {
				logger.Info("Scheduled inventory reconciled", zap.String("dealershipId", p.DealershipID), zap.Int("total", total), zap.Int("removed", removed))
			}
			continue
		}

        func() {
        event := inventoryapi.Activity{ID: uuid.NewString(), Phase: "scrape", Trigger: "scheduled", Status: "failed", SourceURL: p.URL, StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Message: "Scrape did not complete"}
        diagnosticContext, diagnostics := scrape.WithDiagnostics(context.Background())
        diagnostics.SetAttempt(1)
        diagnostics.Add(model.DiagnosticEvent{Stage:"scheduled",URL:p.URL,Message:"job="+jobName+"; schedule="+scheduleType})
        started := time.Now().UTC()
        observedAt := started
        recorded:=false
        defer func(){
            if recorded {return}
            diagnostics.Add(model.DiagnosticEvent{Stage:"not_imported",URL:p.URL,Message:event.Message})
            record:=model.ScrapeResult{ResultID:event.ID,DealershipID:p.DealershipID,SourceURL:p.URL,Status:model.RunStatusFailed,StartedAt:started,FinishedAt:time.Now().UTC(),FailureReason:scrape.DiagnosticText(event.Message),Diagnostics:diagnostics.Snapshot()}
            storeCtx,storeCancel:=context.WithTimeout(context.Background(),3*time.Second)
            defer storeCancel()
            if err:=resultStore.UpsertResult(storeCtx,record);err!=nil {logger.Warn("diagnostic result save failed",zap.String("resultId",event.ID),zap.Error(err))}
        }()
        defer func() {
            if err := invClient.ReportActivity(p.DealershipID, p.AccountID, event); err != nil { logger.Warn("scheduled scrape activity report failed", zap.Error(err)) }
        }()
		if templateErr != nil {
			event.Message = templateErr.Error()
			return
		}
		var res scrape.RunResult

		// Hybrid mode: statically cache-only URLs and URLs auto-flagged as
		// bot-protected on this host are served from the synced cache.
		listingHost := scrape.ServerListingHost(p.URL)
		serverListing := listingHost != ""
		requireLive := template.RequiresLiveInventory() || listingHost == "cardomemi.com"
		// Frankman's public feed is a different endpoint from the listing page.
		// A cached listing-page scrape may contain only a subset of its vehicles.
		_, frankman := scrape.FrankmanInventoryScope(p.URL)
		if !frankman && requireLive && useCache {
			event.Message = template.LiveInventoryConflict()
			return
		}
		if !frankman && !useCache && !template.RequiresLiveInventory() && !serverListing {
			if flagged, ferr := resultStore.IsProtectedURL(context.Background(), p.URL); ferr == nil && flagged {
				useCache = true
			}
		}
        maxAge := 24*time.Hour
        if scheduleType == "weekly" { maxAge *= 7 }
		if frankman {
			runCtx, cancel := context.WithTimeout(diagnosticContext, cfg.DefaultRunTimeout())
			res = scraper.ScrapeOnceWithOptions(runCtx, p.URL, config.SiteConfig{Name: "frankman"}, scrape.Options{
				DealershipID: p.DealershipID,
			})
			cancel()
			if len(res.Errors) > 0 {
				event.Message = "Frankman inventory feed: " + res.Errors[0].Message
				return
			}
			event.Status = "success"
			event.Message = ""
		} else if desktop, ok := store.WindowsInventory(diagnosticContext, resultStore, p.DealershipID, p.URL, maxAge); ok && !requireLive {
            res = scrape.RunResult{Items: desktop.Items}
            observedAt = desktop.UpdatedAt
            event.Status = "cached"
            event.Message = "Synced inventory uploaded at "+desktop.UpdatedAt.Format(time.RFC3339)
            diagnostics.Add(model.DiagnosticEvent{Stage:"cache",URL:p.URL,Count:len(desktop.Items),Message:event.Message})
        } else if useCache {
			cached, cerr := resultStore.GetCachedInventory(context.Background(), p.URL)
			if cerr != nil {
				logger.Warn("cache-first url has no cached inventory, skipping",
					zap.String("job", jobName), zap.String("url", p.URL), zap.Error(cerr))
                event.Message = "Cache-only source has no cached inventory"
				return
			}
			res = scrape.RunResult{Items: cached.Items}
			observedAt = cached.UpdatedAt
            diagnostics.Add(model.DiagnosticEvent{Stage:"cache",URL:p.URL,Count:len(cached.Items),Message:"Cache updated at "+cached.UpdatedAt.UTC().Format(time.RFC3339)})
            event.Status = "cached"; event.Message = "Used cached inventory from " + cached.UpdatedAt.UTC().Format(time.RFC3339)
			logger.Info("served from cache",
				zap.String("job", jobName), zap.String("url", p.URL),
				zap.Int("items", len(cached.Items)), zap.Time("cachedAt", cached.UpdatedAt))
		} else {
			resolveCtx, resolveCancel := context.WithTimeout(diagnosticContext, 60*time.Second)
			site, err := resolveSite(resolveCtx, logger, siteLoader, discoverClient, scraper, p.DealershipID, p.URL)
			resolveCancel()
			if err != nil {
				logger.Warn("site config resolve failed, skipping", zap.String("job", jobName), zap.String("dealershipId", p.DealershipID), zap.Error(err))
                event.Message = "Site configuration failed: " + err.Error()
				return
			}

			runCtx, runCancel := context.WithTimeout(diagnosticContext, cfg.DefaultRunTimeout())
			// A preview limit must not truncate a scheduled import.
			if site.VerifiesListing() {
				site.ListPage.MaxItems = 0
			}
			res = scraper.ScrapeOnceWithOptions(runCtx, p.URL, site, scrape.Options{
				DealershipID:       p.DealershipID,
				SourceURL:          p.URL,
				BrowserStrategy:    "rod_first",
				EnableAIEnrichment: scraper.AIEnricher != nil,
			})
			runCancel()

			event.Status = "success"; event.Message = ""
            if len(res.Items) == 0 { event.Status = "failed"; event.Message = "No inventory items returned" } else if len(res.Errors) > 0 { event.Status = "partial_success" }
            if len(res.Errors) > 0 { event.Message = res.Errors[0].Message }

            // Hybrid mode: bot-blocked -> flag for cache-first and fall back to
			// any synced cache instead of upserting an empty result.
			if len(res.Items) == 0 && !site.RequiresLiveInventory() && !serverListing && scrape.IsBotProtectionFailure(res.Errors) {
				if ferr := resultStore.FlagProtectedURL(context.Background(), store.ProtectedURL{SourceURL: p.URL, Reason: "bot-blocked in scheduled job"}); ferr == nil {
					logger.Info("url flagged as bot-protected by scheduled job", zap.String("job", jobName), zap.String("url", p.URL))
				}
				if cached, cerr := resultStore.GetCachedInventory(context.Background(), p.URL); cerr == nil {
					res = scrape.RunResult{Items: cached.Items}
					observedAt = cached.UpdatedAt
            diagnostics.Add(model.DiagnosticEvent{Stage:"cache",URL:p.URL,Count:len(cached.Items),Message:"Cache updated at "+cached.UpdatedAt.UTC().Format(time.RFC3339)})
                    event.Status = "cached"; event.Message = "Live scrape failed; used cached inventory from " + cached.UpdatedAt.UTC().Format(time.RFC3339) + ": " + event.Message
					logger.Info("served from cache after bot-protection failure",
						zap.String("job", jobName), zap.String("url", p.URL), zap.Int("items", len(cached.Items)))
				} else {
					logger.Warn("bot-blocked with no cache; skipping upsert of empty result",
						zap.String("job", jobName), zap.String("url", p.URL))
					return
				}
			}
		}

        event.ItemCount = model.ScrapedInventoryCount(res.Items)
        if event.ItemCount == 0 && event.Status == "cached" { event.Status = "failed"; event.Message = "Cached inventory is empty" }
		record := model.ScrapeResult{
			ResultID:     event.ID,
            Diagnostics: diagnostics.Snapshot(),
			DealershipID: p.DealershipID,
			SourceURL:    p.URL,
			Status:       model.RunStatusSuccess,
			StartedAt:    started,
			FinishedAt:   time.Now().UTC(),
			TotalItems:   model.ScrapedInventoryCount(res.Items),
			SuccessItems: model.ScrapedInventoryCount(res.Items),
			ErrorCount:   len(res.Errors),
			Items:        res.Items,
			Errors:       res.Errors,
		}
		// A failed scrape with no rows is not a partial import.
		if event.Status == "failed" && (template.RequiresLiveInventory() || serverListing || len(res.Errors) > 0) {
			record.Status = model.RunStatusFailed
			record.FailureReason = scrape.DiagnosticText(event.Message)
		} else if len(res.Errors) > 0 {
			record.Status = model.RunStatusPartial
		}
		if err := resultStore.UpsertResult(context.Background(), record); err != nil {
			logger.Error("result store upsert failed", zap.String("resultId", record.ResultID), zap.Error(err))
		}

		recorded=true
		if template.VerifiesListing() && (len(res.Errors) != 0 || len(res.Items) == 0 || len(res.Items) != res.AdvertisedTotal) {
			return
		}
        out = append(out, scrapedPage{page: p, observedAt: observedAt, items: res.Items,resultID:record.ResultID,diagnostics:diagnostics,frankmanValidUntil:res.FrankmanValidUntil})
        }()
	}
	return out
}

func pageMatchesSchedule(page inventoryapi.PageEntry, scheduleType string) bool {
	requested := strings.ToLower(strings.TrimSpace(scheduleType))
	if page.ScrapeFrequencyMinutes > 0 {
		if page.ScrapeFrequencyMinutes == 7*24*60 {
			return requested == "weekly"
		}
		return requested == "daily"
	}
	configured := strings.ToLower(strings.TrimSpace(page.Schedule.Type))
	if requested == "daily" {
		return configured == "" || configured == "daily"
	}
	return configured == requested
}

func listInventoryPages(logger *zap.Logger, invClient *inventoryapi.Client, jobName string) ([]inventoryapi.PageEntry, error) {
	listCtx, listCancel := context.WithTimeout(context.Background(), 30*time.Second)
	pages, err := invClient.ListPages(listCtx)
	listCancel()
	if err != nil {
		logger.Error("inventory api list failed", zap.String("job", jobName), zap.Error(err))
		return nil, err
	}
	return pages, nil
}

func runSpreadsheetSyncPages(logger *zap.Logger, invClient *inventoryapi.Client, pages []inventoryapi.PageEntry) {
	for _, page := range pages {
		if !page.SpreadsheetSyncEnabled() {
			continue
		}
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		err := invClient.SyncAccountInventorySources(syncCtx, page.AccountID)
		syncCancel()
		if err != nil {
			logger.Error("spreadsheet sync failed", zap.String("schedule", "daily"), zap.String("accountID", page.AccountID), zap.Error(err))
			continue
		}
		logger.Info("spreadsheet synced", zap.String("schedule", "daily"), zap.String("accountID", page.AccountID))
	}
}

func runDailyUpsert(logger *zap.Logger, cfg config.Config, scraper scrape.Service, siteLoader config.Loader, discoverClient *discovery.Client, resultStore store.ResultStore, invClient *inventoryapi.Client) {
	pages, err := listInventoryPages(logger, invClient, "daily-upsert")
	if err != nil {
		return
	}
	runSpreadsheetSyncPages(logger, invClient, pages)
	runScheduledUpsertWithPages(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient, "daily-upsert", "daily", pages)
}

func runWeeklyUpsert(logger *zap.Logger, cfg config.Config, scraper scrape.Service, siteLoader config.Loader, discoverClient *discovery.Client, resultStore store.ResultStore, invClient *inventoryapi.Client) {
	runScheduledUpsert(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient, "weekly-upsert", "weekly")
}

func runScheduledUpsert(logger *zap.Logger, cfg config.Config, scraper scrape.Service, siteLoader config.Loader, discoverClient *discovery.Client, resultStore store.ResultStore, invClient *inventoryapi.Client, jobName, scheduleType string) {
	runScheduledUpsertWithPages(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient, jobName, scheduleType, nil)
}

func runScheduledUpsertWithPages(logger *zap.Logger, cfg config.Config, scraper scrape.Service, siteLoader config.Loader, discoverClient *discovery.Client, resultStore store.ResultStore, invClient *inventoryapi.Client, jobName, scheduleType string, pages []inventoryapi.PageEntry) {
	for _, sp := range scrapeAllPages(logger, cfg, scraper, siteLoader, discoverClient, resultStore, invClient, jobName, scheduleType, pages) {
		items := make([]model.InventoryItem, 0, len(sp.items))
		for _, it := range sp.items {
			if it.StockID == "" {
				continue
			}
			items = append(items, it)
		}
		if len(items) == 0 {
            sp.diagnostics.Add(model.DiagnosticEvent{Stage:"import_skipped",URL:sp.page.URL,Message:"No rows with stock IDs to import"})
            saveImportDiagnostics(logger,resultStore,sp)
			logger.Info("no inventory to upsert", zap.String("dealershipId", sp.page.DealershipID), zap.String("accountID", sp.page.AccountID))
            if err := invClient.ReportActivity(sp.page.DealershipID, sp.page.AccountID, inventoryapi.Activity{ID: uuid.NewString(), Phase: "import", Trigger: "scheduled", Status: "skipped", SourceURL: sp.page.URL, StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Message: "No rows with stock IDs to import"}); err != nil { logger.Warn("skipped import activity report failed", zap.Error(err)) }
			continue
		}
		postCtx, postCancel := context.WithTimeout(context.Background(), 60*time.Second)
        importStarted:=time.Now()
		var importErr error
		if _, frankman := scrape.FrankmanInventoryScope(sp.page.URL); frankman {
			var receipt string
			// The schedule scrapes all dealers before it sends imports. The
			// provider snapshot can age out while another dealer is scraping.
			receipt, importErr = inventoryapi.SignFrankmanInventory(cfg.ServiceKey, sp.page.DealershipID, sp.page.URL, sp.items, sp.frankmanValidUntil)
			if importErr == nil {
				importErr = invClient.UpsertInventoryWithReceipt(postCtx, sp.page.AccountID, sp.page.DealershipID, sp.items, "scheduled", sp.page.URL, receipt)
			} else if err := invClient.ReportActivity(sp.page.DealershipID, sp.page.AccountID, inventoryapi.Activity{
				ID: uuid.NewString(), Phase: "import", Trigger: "scheduled", Status: "failed",
				SourceURL: sp.page.URL, StartedAt: importStarted.UTC().Format(time.RFC3339Nano), Message: importErr.Error(),
			}); err != nil {
				logger.Warn("Frankman import activity report failed", zap.Error(err))
			}
		} else {
			importErr = invClient.UpsertObservedInventory(postCtx, sp.page.AccountID, sp.page.DealershipID, items, "scheduled", sp.page.URL, sp.observedAt)
		}
        postCancel()
        message:="Import acknowledged"; if importErr!=nil {message=importErr.Error()}
        sp.diagnostics.Add(model.DiagnosticEvent{Stage:"import",URL:sp.page.URL,Count:len(items),DurationMS:time.Since(importStarted).Milliseconds(),Message:message})
        saveImportDiagnostics(logger,resultStore,sp)

		if err := importErr; err != nil {
			logger.Error("inventory api upsert failed", zap.String("accountID", sp.page.AccountID), zap.Error(err))
		} else {
			logger.Info("inventory upserted", zap.String("accountID", sp.page.AccountID), zap.Int("count", len(items)))
		}
	}
}

func saveImportDiagnostics(logger *zap.Logger, resultStore store.ResultStore, sp scrapedPage) {
    ctx,cancel:=context.WithTimeout(context.Background(),3*time.Second)
    defer cancel()
    record,err:=resultStore.GetResult(ctx,sp.resultID)
    if err!=nil {logger.Warn("import diagnostics read failed",zap.String("resultId",sp.resultID),zap.Error(err));return}
    record.Diagnostics=sp.diagnostics.Snapshot()
    if err:=resultStore.UpsertResult(ctx,record);err!=nil {logger.Warn("import diagnostics save failed",zap.String("resultId",sp.resultID),zap.Error(err))}
}

func newLogger(errorLogPath string) (*zap.Logger, func(), error) {
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	encoder := zapcore.NewJSONEncoder(encCfg)

	consoleCore := zapcore.NewCore(encoder, zapcore.Lock(os.Stderr), zapcore.InfoLevel)
	cores := []zapcore.Core{consoleCore}

	closeFn := func() {}
	if errorLogPath != "" {
		if dir := filepath.Dir(errorLogPath); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, nil, fmt.Errorf("create error log dir: %w", err)
			}
		}
		f, err := os.OpenFile(errorLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, nil, fmt.Errorf("open error log: %w", err)
		}
		closeFn = func() { _ = f.Close() }
		cores = append(cores, zapcore.NewCore(encoder, zapcore.Lock(zapcore.AddSync(f)), zapcore.ErrorLevel))
	}

	return zap.New(zapcore.NewTee(cores...), zap.AddCaller(), zap.AddStacktrace(zapcore.ErrorLevel)), closeFn, nil
}

func resolveSite(ctx context.Context, logger *zap.Logger, siteLoader config.Loader, discoverClient *discovery.Client, scraper scrape.Service, dealershipID, sourceURL string) (config.SiteConfig, error) {
	resolver := sites.Resolver{
		Loader:   siteLoader,
		Discover: discoverClient,
		Browser:  scraper.Browser,
		Fetcher:  scraper.Fetcher,
		Logger:   logger,
	}
	return resolver.Resolve(ctx, dealershipID, sourceURL)
}
