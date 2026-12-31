package scrape

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"github.com/drewlesueur/tts-inventory-getter/internal/model"
	"go.uber.org/zap"
)

// CookieStore is a thread-safe cookie map.
// On startup it reads from .env; if a persist file exists it takes precedence.
// API updates are written to the persist file so they survive restarts.
type CookieStore struct {
	mu          sync.RWMutex
	cookies     map[string]string
	PersistPath string
}

func NewCookieStore(initial map[string]string) *CookieStore {
	c := &CookieStore{cookies: make(map[string]string)}
	for k, v := range initial {
		c.cookies[k] = v
	}
	return c
}

// LoadPersisted merges the persist file over the initial map (file wins).
// Call once at startup after setting PersistPath.
func (c *CookieStore) LoadPersisted() error {
	if c.PersistPath == "" {
		return nil
	}
	b, err := os.ReadFile(c.PersistPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	persisted := make(map[string]string)
	if err := json.Unmarshal(b, &persisted); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range persisted {
		c.cookies[k] = v
	}
	return nil
}

// Set updates a cookie in memory and writes the full map to PersistPath.
func (c *CookieStore) Set(name, value string) error {
	c.mu.Lock()
	c.cookies[name] = value
	snapshot := make(map[string]string, len(c.cookies))
	for k, v := range c.cookies {
		snapshot[k] = v
	}
	c.mu.Unlock()

	if c.PersistPath == "" {
		return nil
	}
	b, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.PersistPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(c.PersistPath, b, 0o644)
}

func (c *CookieStore) Get() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]string, len(c.cookies))
	for k, v := range c.cookies {
		out[k] = v
	}
	return out
}

func (c *CookieStore) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.cookies)
}

type Service struct {
	Browser            Browser
	AltBrowser         Browser
	NorthshoreBrowser  Browser
	Fetcher            Fetcher
	DetailFetcher      DetailFetcher
	BatchDetailFetcher *BatchDetailFetcher
	Extractors         []Extractor
	Concurrency        int
	AIEnricher         *AIEnricher
	Logger             *zap.Logger
	DefaultCookies     *CookieStore
}

type unsafeFetcher interface {
	FetchUnsafe(ctx context.Context, url string) (string, error)
}

func (s Service) ScrapeOnce(ctx context.Context, sourceURL string, site config.SiteConfig) RunResult {
	return s.ScrapeOnceWithOptions(ctx, sourceURL, site, Options{})
}

func (s Service) ScrapeOnceWithOptions(ctx context.Context, sourceURL string, site config.SiteConfig, opts Options) (result RunResult) {
	if site.Name == config.NorthshoreSite {
		s = s.northshoreService()
		opts.BrowserStrategy = "chromium"
	}
    ctx, diagnostics := WithDiagnostics(ctx)
    started := time.Now()
    diagnostics.Add(model.DiagnosticEvent{Stage:"configuration", Method:opts.BrowserStrategy, URL:sourceURL, Message:fmt.Sprintf("site=%s; cardSelector=%s; maxPages=%d; maxItems=%d; detailsSkipped=%t; batchDetails=%t; inlineDetails=%t; enrichment=%t",site.Name,site.ListPage.CardSelector,site.ListPage.Pagination.MaxPages,site.ListPage.MaxItems,site.DetailPage.Skip,s.BatchDetailFetcher!=nil,s.DetailFetcher!=nil,opts.EnableAIEnrichment)})
    defer func() {
        message := fmt.Sprintf("items=%d; errors=%d",len(result.Items),len(result.Errors))
        if ctx.Err()!=nil { message += "; context="+ctx.Err().Error() }
        diagnostics.Add(model.DiagnosticEvent{Stage:"completed",URL:sourceURL,Count:len(result.Items),DurationMS:time.Since(started).Milliseconds(),Message:message})
        for _, failure:=range result.Errors {
            diagnostics.Add(model.DiagnosticEvent{Stage:"error",Method:failure.Code,URL:failure.ItemURL,Message:failure.Message})
        }
        result.Diagnostics = diagnostics.Snapshot()
    }()
	reportProgress(opts, "started", 0)
	if certifiedOnly, frankman := FrankmanInventoryScope(sourceURL); frankman {
		items, deadline, err := fetchFrankmanInventory(ctx, opts.DealershipID, certifiedOnly)
		if err != nil {
			return RunResult{Errors: []model.StructuredError{{Code: "FRANKMAN_FEED_FAILED", Message: err.Error()}}}
		}
		diagnostics.Add(model.DiagnosticEvent{Stage: "inventory_feed", Method: "frankman", URL: sourceURL, Count: len(items)})
		return RunResult{Items: items, FrankmanValidUntil: deadline}
	}
	if host := ServerListingHost(sourceURL); host != "" {
		return s.scrapeServerListings(ctx, sourceURL, host, site.ListPage.MaxItems, opts)
	}
	if config.IsRedRockNewInventory(sourceURL) {
		items, err := s.redRockInventory(ctx, sourceURL, site, opts)
		if err != nil {
			return RunResult{Errors: []model.StructuredError{{Code: "INCOMPLETE_INVENTORY", Message: err.Error()}}}
		}
		return RunResult{Items: limitIndexItems(items, site.ListPage.MaxItems), AdvertisedTotal: len(items)}
	}
	if config.IsCarvinATXInventoryURL(sourceURL) {
		return s.scrapeCarvinATX(ctx, sourceURL, site, opts)
	}
	if site.MotiveSearchKey != "" {
		return scrapeBentonNew(ctx, sourceURL, site, opts)
	}
	if site.CarsCommerce != nil {
		return scrapeCarsCommerce(ctx, sourceURL, site, opts)
	}
	// Merge default cookies with per-request cookies (per-request takes precedence).
	cookies := opts.Cookies
	if s.DefaultCookies != nil && s.DefaultCookies.Len() > 0 {
		merged := s.DefaultCookies.Get()
		for k, v := range opts.Cookies {
			merged[k] = v
		}
		cookies = merged
	}
	sourceURL = config.InventoryListingURL(sourceURL)
	s = s.directListingService(site.Name)
	if site.Name == config.CRSSite || site.Name == config.NorthshoreSite {
		// A regex fallback can synthesize stock from a VIN even when the
		// dealer stock cell is absent. Only use explicitly labeled cards.
		s.Extractors = []Extractor{DOMExtractor{}}
	}
	firstHTML, renderErr := s.fetchListHTML(ctx, sourceURL, site, opts.BrowserStrategy, cookies)
	if renderErr != nil {
		reportProgress(opts, "render_failed", 0)
		return RunResult{Errors: []model.StructuredError{{Code: "SCRAPE_RENDER_FAILED", Message: renderErr.Error()}}}
	}
	reportProgress(opts, "list_fetched", countCards(firstHTML, site.ListPage.CardSelector))
	detectedTotal, advertisedTotal := detectInventoryTotals(firstHTML, site)
	effectiveMaxItems := effectiveMaxItems(site.ListPage.MaxItems, detectedTotal)
	if site.Name == config.CRSSite || site.Name == config.NorthshoreSite || site.DealerCarSearchGrid {
		// Validate the entire listing before applying a preview limit.
		effectiveMaxItems = 0
	}
	if s.Logger != nil {
		s.Logger.Info("scrape pagination baseline",
			zap.String("sourceUrl", sourceURL),
			zap.Int("detectedTotal", detectedTotal),
			zap.Int("configuredMaxPages", site.ListPage.Pagination.MaxPages),
			zap.Int("effectiveMaxItems", effectiveMaxItems),
			zap.String("cardSelector", site.ListPage.CardSelector),
		)
	}
	optsWithCookies := opts
	optsWithCookies.Cookies = cookies
	pages, pageErrs := s.collectPaginatedHTML(ctx, sourceURL, firstHTML, site, effectiveMaxItems, opts.BrowserStrategy, optsWithCookies)
    diagnostics.Add(model.DiagnosticEvent{Stage:"pagination",URL:sourceURL,Count:len(pages),Message:fmt.Sprintf("detectedTotal=%d; effectiveMaxItems=%d; paginationErrors=%d",detectedTotal,effectiveMaxItems,len(pageErrs))})
	cardCount := countCollectedCards(pages, site.ListPage.CardSelector)
	reportProgress(opts, "pages_collected", cardCount)
	// The extraction limit below can hide extra cards when the first page's
	// count is stale. Check the complete listing before applying that limit.
	if site.RequireCompleteInventory {
		if advertisedTotal <= 0 || cardCount != advertisedTotal {
			pageErrs = append(pageErrs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: fmt.Sprintf("found %d listing cards, expected %d", cardCount, advertisedTotal)})
		}
		for _, page := range pages[1:] {
			if _, n := detectInventoryTotals(page.html, site); n > 0 && n != advertisedTotal {
				pageErrs = append(pageErrs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: "inventory count changed during pagination", ItemURL: page.url})
				break
			}
		}
		if len(pageErrs) > 0 {
			return RunResult{Errors: pageErrs, AdvertisedTotal: advertisedTotal}
		}
	}
	if site.Name == config.CRSSite {
		if err := validateCRSPages(pages, site, advertisedTotal); err != nil {
			return RunResult{Errors: append(pageErrs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: err.Error()}), AdvertisedTotal: advertisedTotal}
		}
	}

	allItems := make([]model.InventoryItem, 0)
	errs := make([]model.StructuredError, 0, len(pageErrs))
	errs = append(errs, pageErrs...)
	var expectedGrid map[string]string
	if site.DealerCarSearchGrid {
		if len(pageErrs) != 0 {
			return RunResult{Errors: pageErrs}
		}
		var err error
		expectedGrid, err = gridIdentities(pages, site)
		if err != nil {
			return RunResult{Errors: []model.StructuredError{{Code: "INCOMPLETE_INVENTORY", Message: err.Error()}}}
		}
		advertisedTotal = len(expectedGrid)
	}
	var expectedGoliathDetails int
	for _, page := range pages {
		// These single-page templates have an authoritative inventory index.
		// Do not also extract the partial set of visible cards.
		switch site.Name {
		case mountainAutoSite:
			items, err := mountainAutoListings(page.html)
			if err != nil {
				return RunResult{Errors: []model.StructuredError{{Code: "INVALID_INVENTORY", Message: err.Error()}}}
			}
			advertisedTotal = len(items)
			allItems = append(allItems, limitIndexItems(items, site.ListPage.MaxItems)...)
			reportItemsProgress(opts, "items_extracted", allItems)
			continue
		case usedVWAudiSite:
			items, failures := extractUsedVWAudi(page.html)
			allItems = append(allItems, limitIndexItems(items, site.ListPage.MaxItems)...)
			errs = append(errs, failures...)
			reportItemsProgress(opts, "items_extracted", allItems)
			continue
		case goliathSite:
			items, err := goliathListings(ctx, s.Fetcher, page.html)
			if err != nil {
				return RunResult{Errors: []model.StructuredError{{Code: "INVENTORY_INDEX_FAILED", Message: err.Error()}}}
			}
			advertisedTotal = len(items)
			items = limitIndexItems(items, site.ListPage.MaxItems)
			expectedGoliathDetails = len(items)
			allItems = append(allItems, items...)
			continue
		}
		haveStructuredItems := false
		for _, ex := range s.Extractors {
			if _, isRegex := ex.(RegexExtractor); isRegex && haveStructuredItems {
				continue
			}
			items, e := ex.Extract(ctx, page.html, page.url, site)
            RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"extraction",Method:fmt.Sprintf("%T",ex),URL:page.url,Count:len(items),Message:fmt.Sprintf("items=%d; errors=%d",len(items),len(e))})
			if len(items) > 0 {
				if _, isRegex := ex.(RegexExtractor); !isRegex {
					haveStructuredItems = true
				}
			}
			allItems = append(allItems, items...)
			errs = append(errs, e...)
			reportItemsProgress(opts, "items_extracted", allItems)
		}
		// Dedupe before measuring: several extractors run over the same page, so
		// a raw count reaches the cap at a fraction of the real inventory and
		// truncates the walk early (Dedupe is stable across repeated passes).
		if effectiveMaxItems > 0 {
			allItems = Dedupe(allItems)
			if len(allItems) >= effectiveMaxItems {
				allItems = allItems[:effectiveMaxItems]
				reportItemsProgress(opts, "items_limited", allItems)
				break
			}
		}
	}
	for i := range allItems {
		allItems[i] = NormalizeItem(sourceURL, allItems[i])
		allItems[i] = applyItemAliases(allItems[i], opts.DealershipID, opts.SourceURL)
	}
	allItems = Dedupe(allItems)
	reportItemsProgress(opts, "items_deduped", allItems)
	if site.Name == config.NorthshoreSite {
		if len(pageErrs) > 0 || advertisedTotal == 0 || len(allItems) != advertisedTotal {
			message := fmt.Sprintf("Northshore inventory incomplete: expected %d vehicles, extracted %d", advertisedTotal, len(allItems))
			return RunResult{Errors: append(errs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: message}), AdvertisedTotal: advertisedTotal}
		}
		allItems = limitIndexItems(allItems, site.ListPage.MaxItems)
	}
	if len(allItems) > 0 {
		filteredErrs := make([]model.StructuredError, 0, len(errs))
		for _, e := range errs {
			if e.Code == "FALLBACK_EMPTY" {
				continue
			}
			filteredErrs = append(filteredErrs, e)
		}
		errs = filteredErrs
	}

	// Detail fetching is on for every site unless explicitly skipped. Most list
	// pages omit VIN, stock or mileage entirely, and the detail-page heuristics
	// recover them without any per-site selectors — so opting in per config meant
	// silently shipping incomplete records. Costs one request per vehicle.
	detailsWanted := !site.DetailPage.Skip
	if detailsWanted && s.BatchDetailFetcher != nil {
		// Render all detail pages in one Camoufox session (fast, DataDome-safe).
		// On error (e.g. run deadline killed the batch) populated still carries
		// details for every page fetched before the failure — keep those.
		populated, derr := s.BatchDetailFetcher.PrefetchAndPopulate(ctx, allItems, site)
		if populated != nil {
			allItems = populated
		}
		if derr != nil {
			errs = append(errs, model.StructuredError{Code: "DETAIL_FETCH_FAILED", Message: derr.Error()})
			if s.Logger != nil {
				s.Logger.Warn("batch detail fetch failed", zap.Error(derr))
			}
			// The batch layer needs a working python env; when it dies (missing
			// curl_cffi/camoufox on a fresh deploy, deadline kill) the inline Go
			// fetcher still recovers details over plain HTTP for unprotected
			// sites instead of shipping every vehicle with empty fields.
			if s.DetailFetcher != nil {
				errs = append(errs, s.fetchDetailsInline(ctx, allItems, site, sourceURL, opts)...)
			}
		}
		reportItemsProgress(opts, "details_completed", allItems)
	} else if detailsWanted && s.DetailFetcher != nil {
		errs = append(errs, s.fetchDetailsInline(ctx, allItems, site, sourceURL, opts)...)
		reportItemsProgress(opts, "details_completed", allItems)
	}
	for i := range allItems {
		allItems[i] = NormalizeItem(sourceURL, allItems[i])
		allItems[i] = applyItemAliases(allItems[i], opts.DealershipID, opts.SourceURL)
	}
	allItems = Dedupe(allItems)
	if site.Name == goliathSite {
		if err := validateGoliathInventory(allItems, expectedGoliathDetails); err != nil {
			return RunResult{Errors: append(errs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: err.Error()}), AdvertisedTotal: advertisedTotal}
		}
	}
	allItems, invalidCount := filterInvalidInventoryItems(allItems, site.Name)
	if site.Name == config.CRSSite {
		stocks, vins, listings := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, item := range allItems {
			stocks[item.StockID] = true
			vins[item.VIN] = true
			listings[item.URL] = true
		}
		if advertisedTotal == 0 || len(errs) != 0 || len(allItems) != advertisedTotal ||
			len(stocks) != advertisedTotal || len(vins) != advertisedTotal || len(listings) != advertisedTotal {
			msg := fmt.Sprintf("CRS inventory incomplete: expected %d vehicles, received %d rows with %d distinct stocks, %d VINs and %d listings", advertisedTotal, len(allItems), len(stocks), len(vins), len(listings))
			return RunResult{Errors: append(errs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: msg}), AdvertisedTotal: advertisedTotal}
		}
		allItems = limitIndexItems(allItems, site.ListPage.MaxItems)
	}
	RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"validation",URL:sourceURL,Count:len(allItems),Message:fmt.Sprintf("accepted=%d; rejected=%d",len(allItems),invalidCount)})
    if invalidCount > 0 {
		errs = append(errs, model.StructuredError{
			Code:    "INVALID_ITEMS_FILTERED",
			Message: fmt.Sprintf("discarded %d extracted rows that did not contain credible vehicle data", invalidCount),
		})
	}
	reportItemsProgress(opts, "details_deduped", allItems)

	if opts.EnableAIEnrichment && s.AIEnricher != nil {
		for i := range allItems {
			enriched, err := s.AIEnricher.Enrich(ctx, allItems[i], sourceURL)
            if err != nil { RecordDiagnostic(ctx, model.DiagnosticEvent{Stage:"enrichment",URL:allItems[i].URL,Message:err.Error()}) }
			if err != nil {
				continue
			}
			if site.Name == config.NorthshoreSite {
				enriched.Price = allItems[i].Price
				enriched.VehicleListPrice = allItems[i].VehicleListPrice
			}
			allItems[i] = applyItemAliases(NormalizeItem(sourceURL, enriched), opts.DealershipID, opts.SourceURL)
			reportItemsProgress(opts, "ai_progress", allItems)
		}
		allItems = Dedupe(allItems)
		reportItemsProgress(opts, "ai_completed", allItems)
	}

	if len(allItems) == 0 {
		errs = append(errs, model.StructuredError{Code: "NO_ITEMS", Message: fmt.Sprintf("no inventory found for %s", sourceURL)})
	}
	if site.DealerCarSearchGrid {
		if len(errs) != 0 || !matchesGrid(allItems, expectedGrid) {
			return RunResult{Errors: append(errs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: "extracted vehicles do not match DealerCarSearch listings"})}
		}
		allItems = limitIndexItems(allItems, site.ListPage.MaxItems)
	}
	if site.RequireCompleteInventory {
		if err := validateCompleteInventory(allItems, advertisedTotal); err != nil || len(errs) > 0 {
			if err != nil {
				errs = append(errs, model.StructuredError{Code: "INCOMPLETE_INVENTORY", Message: err.Error()})
			}
			return RunResult{Errors: errs, AdvertisedTotal: advertisedTotal}
		}
	}
	reportItemsProgress(opts, "completed", allItems)
	return RunResult{Items: allItems, Errors: errs, AdvertisedTotal: advertisedTotal}
}

var inventoryVINPattern = regexp.MustCompile(`^[A-HJ-NPR-Z0-9]{17}$`)
var inventoryStockSeparators = regexp.MustCompile(`[^A-Z0-9]`)

func validateCompleteInventory(items []model.InventoryItem, expected int) error {
	if expected <= 0 || len(items) != expected {
		return fmt.Errorf("extracted %d vehicles, expected %d", len(items), expected)
	}
	vins, stocks := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		vin := validVINCandidate(item.VIN)
		stock := inventoryStockSeparators.ReplaceAllString(normalizeStockID(item.StockID), "")
		if vin == "" || !inventoryVINPattern.MatchString(vin) || vins[vin] || stock == "" || stock == "NULL" || isMissingStockID(stock) || stock == vin || stocks[stock] || item.URL == "" {
			return fmt.Errorf("missing or conflicting inventory identity")
		}
		vins[vin], stocks[stock] = true, true
	}
	return nil
}

// filterInvalidInventoryItems prevents navigation, sorting, and filter controls
// from becoming inventory. A real row needs an identifier plus at least one
// independent vehicle signal; a valid VIN alone is sufficiently authoritative.
func filterInvalidInventoryItems(items []model.InventoryItem, siteName string) ([]model.InventoryItem, int) {
	out := make([]model.InventoryItem, 0, len(items))
	invalid := 0
	for _, it := range items {
		vin := validVINCandidate(it.VIN)
		stock := normalizeStockID(it.StockID)
		hasURL := strings.TrimSpace(it.URL) != ""
		hasDescriptiveData := strings.TrimSpace(it.Title) != "" ||
			strings.TrimSpace(it.Price) != "" ||
			strings.TrimSpace(it.Mileage) != "" ||
			strings.TrimSpace(it.PrimaryImage) != "" ||
			strings.TrimSpace(it.Year) != "" ||
			strings.TrimSpace(it.Make) != "" ||
			strings.TrimSpace(it.Model) != ""
		credible := vin != "" ||
			(!isMissingStockID(stock) && (hasURL || hasDescriptiveData)) ||
			(hasURL && hasDescriptiveData)
		// Failed Choice detail requests leave the WordPress post ID in StockID.
		// Only a verified VIN can identify a vehicle for this dealer.
		if siteName == choiceAutoSite && (vin == "" || stock != vin) {
			credible = false
		}
		if !credible {
			invalid++
			continue
		}
		out = append(out, it)
	}
	return out, invalid
}

// detailFetchWouldAddNothing reports whether a listing already carries every
// field the detail page is fetched for. Specs (engine, colour, drivetrain) are
// deliberately excluded: they are refinements, and requiring them would force a
// request for every vehicle on sites that already supply identity and pricing.
func detailFetchWouldAddNothing(it model.InventoryItem) bool {
	// TX Work Trucks can publish a marketing headline without a year or
	// model. The detail page supplies the VIN-matched identity.
	if it.Year == "" && strings.HasPrefix(it.URL, "https://txworktrucks.com/vehicle/") {
		return false
	}
	for _, v := range []string{it.Title, it.URL, it.VIN, it.StockID, it.Price, it.Mileage, it.PrimaryImage} {
		if strings.TrimSpace(v) == "" {
			return false
		}
	}
	return true
}

// fetchDetailsInline runs the per-item detail fetcher over items still missing
// fields, mutating the slice in place. It is both the non-batch path and the
// fallback when the batch python fetcher fails.
func (s Service) fetchDetailsInline(ctx context.Context, allItems []model.InventoryItem, site config.SiteConfig, sourceURL string, opts Options) []model.StructuredError {
	// Concurrency is optional on Service; an unbuffered semaphore would
	// deadlock on the first send.
	concurrency := s.Concurrency
	if concurrency <= 0 {
		concurrency = 4
	}
	sem := make(chan struct{}, concurrency)
	wg := sync.WaitGroup{}
	mu := sync.Mutex{}
	errs := make([]model.StructuredError, 0)
	skipped := 0
	var pending []int
	for idx := range allItems {
		if allItems[idx].URL == "" {
			continue
		}
		// Platforms that hand us a full record up front (Space Auto's search
		// API, Dealer.com's view model) leave nothing for the detail page to
		// add, and firing one request per vehicle at them is pure cost — on
		// bot-protected hosts it is also how an IP gets flagged. Fetch only
		// where a field is actually missing.
		if detailFetchWouldAddNothing(allItems[idx]) {
			skipped++
			continue
		}
		pending = append(pending, idx)
	}
	// Inventory size stays constant while detail requests finish. Publish
	// the work count separately and serialize updates with the item writes.
	checked := 0
	reportDetails := func() {
		if opts.Progress != nil {
			opts.Progress(Progress{Stage: "details_progress", TotalItems: model.ScrapedInventoryCount(allItems),
				DetailsChecked: checked, DetailsTotal: len(pending)})
		}
	}
	if len(pending) > 0 {
		reportDetails()
	}
	for _, idx := range pending {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			timeout := 25 * time.Second
			if site.Name == ultimateSite {
				timeout = ultimateHTTPTimeout
			}
			dctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			item, err := s.DetailFetcher.FetchDetails(dctx, allItems[i], site)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, model.StructuredError{Code: "DETAIL_FETCH_FAILED", Message: err.Error(), ItemURL: allItems[i].URL})
			} else {
				allItems[i] = item
			}
			checked++
			reportDetails()
		}(idx)
	}
	wg.Wait()
	if s.Logger != nil && skipped > 0 {
		s.Logger.Info("detail fetch skipped for already-complete items",
			zap.String("sourceUrl", sourceURL),
			zap.Int("skipped", skipped),
			zap.Int("total", len(allItems)))
	}
	return errs
}

func reportItemsProgress(opts Options, stage string, items []model.InventoryItem) {
	reportProgress(opts, stage, model.ScrapedInventoryCount(items))
}

func reportProgress(opts Options, stage string, totalItems int) {
	if opts.Progress == nil {
		return
	}
	opts.Progress(Progress{Stage: stage, TotalItems: totalItems})
}

type scrapedPageHTML struct {
	url  string
	html string
}

func cookieHeader(cookies map[string]string) string {
	if len(cookies) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

func (s Service) fetchListHTML(ctx context.Context, pageURL string, site config.SiteConfig, strategy string, cookies map[string]string) (resultHTML string, resultErr error) {
    started := time.Now()
    defer func() {
        recordPageDiagnostic(ctx,"listing",strategy,pageURL,"",resultHTML,0,started,resultErr)
        cards:=countCards(resultHTML,site.ListPage.CardSelector)
        RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"listing_cards",URL:pageURL,Count:cards,Message:fmt.Sprintf("cards=%d",cards)})
    }()
	// Primary path: the cookie-aware fetcher (CurlFetcher) self-heals — it tries
	// curl_cffi with the cookie first, then falls back to Camoufox (which bypasses
	// DataDome without any cookie). Always route through it when available, even
	// with no cookie, since Camoufox needs none.
	var html string
	var renderErr error
	source := "none"
	if strings.Contains(strings.ToLower(site.Discovery.Notes), "drivenmotion-store") {
		if h, err := fetchDrivenMotionInventoryHTML(ctx, pageURL); err == nil {
			if s.Logger != nil {
				s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", "go_drivenmotion_store"), zap.Int("cardCount", countCards(h, site.ListPage.CardSelector)))
			}
			return h, nil
		} else if s.Logger != nil {
			s.Logger.Warn("Go Drive N-Motion store fetch failed; falling back", zap.String("url", pageURL), zap.Error(err))
		}
	}

	if strings.Contains(strings.ToLower(site.Discovery.Notes), "hornemotors") {
		if h, err := fetchHorneMotorsInventoryHTML(ctx, pageURL); err == nil {
			if s.Logger != nil {
				s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", "go_hornemotors_api"), zap.Int("cardCount", countCards(h, site.ListPage.CardSelector)))
			}
			return h, nil
		} else if s.Logger != nil {
			s.Logger.Warn("Go Horne Motors API fetch failed; falling back", zap.String("url", pageURL), zap.Error(err))
		}
	}

	if strings.Contains(strings.ToLower(site.Discovery.Notes), "imotor") {
		if h, err := fetchIMotorInventoryHTML(ctx, pageURL); err == nil {
			if s.Logger != nil {
				s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", "go_imotor_api"), zap.Int("cardCount", countCards(h, site.ListPage.CardSelector)))
			}
			return h, nil
		} else if s.Logger != nil {
			s.Logger.Warn("Go iMotor API fetch failed; falling back", zap.String("url", pageURL), zap.Error(err))
		}
	}

	if s.Fetcher != nil {
		if cf, ok := s.Fetcher.(interface {
			FetchWithCookie(context.Context, string, string) (string, error)
		}); ok {
			h, err := cf.FetchWithCookie(ctx, pageURL, cookieHeader(cookies))
			if err == nil {
				if isDataDomeChallenge(h) {
					return "", fmt.Errorf("datadome challenge still present after all bypass strategies")
				}
				// Must run before the card count below: a Space Auto shell ships
				// empty ".vehicle card" skeletons that would otherwise read as a
				// hydrated page and short-circuit the walk with a dozen blanks.
				h = expandSpaceAutoInventory(ctx, pageURL, h)
				h = expandDealerDotComInventory(ctx, pageURL, h)
				h = s.expandTeamVelocityInventory(ctx, pageURL, h, site)
				h, err = s.expandDealerOnInventory(ctx, pageURL, h, site.RequireCompleteInventory)
				if err != nil { return "", err }
				h = s.expandDealerSyncInventory(ctx, pageURL, h)
				cardCount := countCards(h, site.ListPage.CardSelector)
				// A successful HTTP response can still be only the server-rendered shell
				// for client-side inventory apps. If a card selector is configured but
				// absent, continue to a real browser so the inventory can hydrate.
				if site.ListPage.CardSelector == "" || cardCount > 0 {
					if s.Logger != nil {
						fetchSource := "curl_camoufox"
						if site.Name == config.NorthshoreSite {
							fetchSource = "go_http"
						}
						s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", fetchSource), zap.Int("cardCount", cardCount))
					}
					return h, nil
				}
				renderErr = fmt.Errorf("HTTP response contained no configured inventory cards")
				if s.Logger != nil {
					s.Logger.Info("HTTP response is an unhydrated shell; falling back to browser", zap.String("url", pageURL), zap.String("cardSelector", site.ListPage.CardSelector))
				}
				// Retry through the Python layer with its HTTP path disabled
				// before dropping to the Go browsers. Sites that firewall this
				// machine's IP are only reachable through the user's browser,
				// so the Go browsers see a block page and the real cards are
				// lost — signatureautoutah hydrates 424 cards this way.
				if rf, ok := any(s.Fetcher).(interface {
					FetchRendered(context.Context, string, string) (string, error)
				}); ok {
					rh, rerr := rf.FetchRendered(ctx, pageURL, cookieHeader(cookies))
					if s.Logger != nil {
						s.Logger.Info("rendered retry", zap.String("url", pageURL), zap.Int("htmlLen", len(rh)), zap.Int("cards", countCards(rh, site.ListPage.CardSelector)), zap.Error(rerr))
					}
					if rerr == nil {
						if rc := countCards(rh, site.ListPage.CardSelector); rc > 0 {
							if s.Logger != nil {
								s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", "curl_rendered"), zap.Int("cardCount", rc))
							}
							return rh, nil
						}
					}
				}
			}
			if err != nil {
				// The Python fetch layer failed (missing binary, script error, or
				// block). Don't give up: non-protected sites render fine in the Go
				// browsers below, so a Python misconfig must not break them.
				renderErr = fmt.Errorf("fetch failed: %w", err)
				if s.Logger != nil {
					s.Logger.Warn("python fetch layer failed; falling back to Go browsers", zap.String("url", pageURL), zap.Error(err))
				}
			}
		}
	}

	primary := s.Browser
	secondary := s.AltBrowser
	if strings.EqualFold(strings.TrimSpace(strategy), "rod_first") {
		primary, secondary = secondary, primary
	}
	for _, b := range []Browser{primary, secondary} {
		if b == nil {
			continue
		}
		h, err := b.Render(ctx, pageURL, site)
		if err != nil {
			renderErr = err
			if s.Logger != nil {
				s.Logger.Warn("browser render failed", zap.String("url", pageURL), zap.Error(err))
			}
			continue
		}
		html = h
		renderErr = nil
		source = "browser"
		html = expandIMotorInventory(ctx, pageURL, html)
		html = s.expandTeamVelocityInventory(ctx, pageURL, html, site)
		html, err = s.expandDealerOnInventory(ctx, pageURL, html, site.RequireCompleteInventory)
		if err != nil { return "", err }
		html = s.expandDealerSyncInventory(ctx, pageURL, html)
		if b == primary && secondary != nil && site.ListPage.CardSelector != "" && countCards(html, site.ListPage.CardSelector) < 2 {
			continue
		}
		break
	}
	if html == "" {
		if s.Fetcher == nil {
			if renderErr != nil {
				return "", renderErr
			}
			return "", fmt.Errorf("no browser html and fetcher is nil")
		}
		renderErr = Retry(ctx, 1, func() error {
			h, err := s.Fetcher.Fetch(ctx, pageURL)
			if err != nil {
				return err
			}
			html = h
			source = "http_fetch"
			return nil
		})
		if renderErr != nil && isTimeoutLikeErr(renderErr) && s.Browser != nil {
			if h, err := s.Browser.Render(ctx, pageURL, site); err == nil {
				html = h
				renderErr = nil
				source = "browser_retry"
			}
		}
	}
	if renderErr != nil {
		return "", renderErr
	}
	if site.RequireCompleteInventory && site.ListPage.CardSelector == ".dealeron-api-card" && source != "browser" {
		return s.expandDealerOnInventory(ctx, pageURL, html, true)
	}
	// Space Auto markers live in the served HTML, so this applies to the plain
	// fetch path too — unlike the iMotor hook, which only sees browser output.
	html = expandSpaceAutoInventory(ctx, pageURL, html)
	html = expandDealerDotComInventory(ctx, pageURL, html)
	cardCount := 0
	if site.ListPage.CardSelector != "" {
		cardCount = countCards(html, site.ListPage.CardSelector)
		if cardCount == 0 && strings.Contains(strings.ToLower(site.Discovery.Notes), "datadome") {
			return "", fmt.Errorf("protected inventory page returned zero cards; DataDome bypass is unavailable or was challenged")
		}
	}
	if s.Logger != nil {
		s.Logger.Info("list html source", zap.String("url", pageURL), zap.String("source", source), zap.Int("cardCount", cardCount))
	}
	return html, nil
}

func (s Service) collectPaginatedHTML(ctx context.Context, sourceURL, firstHTML string, site config.SiteConfig, maxItems int, strategy string, opts Options) ([]scrapedPageHTML, []model.StructuredError) {
	maxPages := site.ListPage.Pagination.MaxPages
	if maxPages <= 0 {
		maxPages = 20
	}
	if inferredPages := inferDealerSyncPageCount(firstHTML); inferredPages > maxPages {
		// Deploy environments sometimes end up with too-low maxPages (or stale config).
		// If DealerSync metadata clearly indicates more pages, expand safely.
		maxPages = inferredPages
		if maxPages > 200 {
			maxPages = 200
		}
	}
	if s.Logger != nil {
		s.Logger.Info("collect pagination plan",
			zap.String("sourceUrl", sourceURL),
			zap.Int("maxPages", maxPages),
			zap.Int("inferredDealerSyncPages", inferDealerSyncPageCount(firstHTML)),
		)
	}
	pages := []scrapedPageHTML{{url: sourceURL, html: firstHTML}}
	reportProgress(opts, "pages_collected", countCollectedCards(pages, site.ListPage.CardSelector))
	if maxPages == 1 {
		return pages, nil
	}
	seen := map[string]struct{}{sourceURL: {}}
	errs := make([]model.StructuredError, 0)
	idx := 0
	for idx < len(pages) && len(pages) < maxPages {
		cur := pages[idx]
		nextURLs := extractNextPageURLs(cur.url, cur.html, site)
		if len(nextURLs) == 0 && !site.DealerCarSearchGrid {
			nextURLs = inferDealerSyncFallbackURLs(cur.url, cur.html, maxPages-len(pages))
		}
		if s.Logger != nil {
			s.Logger.Info("collect pagination step",
				zap.String("currentUrl", cur.url),
				zap.Int("currentPageIndex", idx),
				zap.Int("nextUrlCount", len(nextURLs)),
				zap.Int("pagesCollected", len(pages)),
			)
		}
		for _, nextURL := range nextURLs {
			if len(pages) >= maxPages {
				break
			}
			if _, ok := seen[nextURL]; ok {
				continue
			}
			var h string
			err := Retry(ctx, 2, func() error {
				pageHTML, ferr := s.fetchListHTML(ctx, nextURL, site, strategy, opts.Cookies)
				if ferr != nil {
					return ferr
				}
				if site.ListPage.CardSelector != "" && countCards(pageHTML, site.ListPage.CardSelector) == 0 {
					return fmt.Errorf("pagination page returned zero inventory cards")
				}
				if site.Name == config.NorthshoreSite {
					if err := validateNorthshorePage(nextURL, pageHTML); err != nil {
						return err
					}
				}
				// The DealerCenter platform sometimes ignores ?PageNumber=N and
				// re-serves page 1; treat a page-number mismatch as a failed
				// fetch so it retries instead of silently duplicating page 1.
				if want := pageNumberParam(nextURL); want > 1 {
					if got := currentPageFromHTML(pageHTML); got > 0 && got != want {
						return fmt.Errorf("requested page %d but got page %d", want, got)
					}
				}
				h = pageHTML
				return nil
			})
			if err != nil {
				errs = append(errs, model.StructuredError{Code: "PAGINATION_FETCH_FAILED", Message: err.Error(), ItemURL: nextURL})
				if s.Logger != nil {
					s.Logger.Warn("pagination fetch failed", zap.String("nextUrl", nextURL), zap.Error(err))
				}
				continue
			}
			seen[nextURL] = struct{}{}
			pages = append(pages, scrapedPageHTML{url: nextURL, html: h})
			reportProgress(opts, "pages_collected", countCollectedCards(pages, site.ListPage.CardSelector))
			if s.Logger != nil {
				s.Logger.Info("pagination page collected", zap.String("nextUrl", nextURL), zap.Int("pagesCollected", len(pages)))
			}
		}
		// The grid's first summary enumerates every remaining page.
		if site.DealerCarSearchGrid { break }
		idx++
	}
	return pages, errs
}

func countCollectedCards(pages []scrapedPageHTML, selector string) int {
	if selector == "" {
		return 0
	}
	total := 0
	for _, page := range pages {
		total += countCards(page.html, selector)
	}
	return total
}

func countCards(html, selector string) int {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return 0
	}
	return doc.Find(selector).Length()
}

// Validate the full inventory index before limiting a preview's detail requests.
func limitIndexItems(items []model.InventoryItem, limit int) []model.InventoryItem {
	if limit > 0 && limit < len(items) {
		return items[:limit]
	}
	return items
}

func effectiveMaxItems(configMax, detectedTotal int) int {
	switch {
	case configMax > 0 && detectedTotal > 0:
		if detectedTotal < configMax {
			return detectedTotal
		}
		return configMax
	case configMax > 0:
		return configMax
	case detectedTotal > 0:
		return detectedTotal
	default:
		return 0
	}
}

// Require a numeric range before "of" (e.g. "1 - 11 of 24") to avoid matching
// page-number patterns like "Page 1 of 1".
var inventoryTotalTextRe = regexp.MustCompile(`(?i)(?:\d+\s*[-–—]\s*\d+\s+of\s+|total\s+)([0-9][0-9,]{0,8})\s*(?:vehicles?|cars?|results?|inventory|listings?)?`)
var inventoryAvailableTextRe = regexp.MustCompile(`(?i)\b([0-9][0-9,]{0,8})\s+(?:vehicles?|cars?|results?|listings?)\s+available\b`)

var selectedCountRe = regexp.MustCompile(`(?i)^([0-9][0-9,]{0,8})\s+results?$`)

// Team Velocity labels the total "Results: 158 Vehicles". Only trust this
// form inside a configured total selector, never in arbitrary page text.
var selectedResultsTotalRe = regexp.MustCompile(`(?i)^results:\s*([0-9][0-9,]{0,8})\s+vehicles?$`)

var explicitInventoryTotalTextRe = regexp.MustCompile(`(?i)\b(?:[0-9]+\s*[-–—]\s*[0-9]+\s+of\s+|total\s+)([0-9][0-9,]{0,8})\s+(?:vehicles?|cars?|results?|listings?)(?:\b|[0-9])`)

// Classic CarsForSale labels the range before the numbers ("Results 1 - 15 of 132").
// Keep this separate from generic totals so a pager or a sidebar cannot set the cap.
var carsForSaleRange = regexp.MustCompile(`(?i)results\s*([0-9,]+)\s*[-–—]\s*([0-9,]+)\s+of\s+([0-9,]+)`)

func carsForSaleTotal(doc *goquery.Document) int {
	if doc.Find("li.vehicle-snapshot").Length() == 0 {
		return 0
	}
	if n := parsePositiveInt(strings.ReplaceAll(doc.Find("input.data-inventory-total-records").First().AttrOr("value", ""), ",", "")); n > 0 {
		return n
	}
	text := strings.Join(strings.Fields(doc.Find("body").Text()), " ")
	if m := carsForSaleRange.FindStringSubmatch(text); len(m) == 4 {
		return parsePositiveInt(strings.ReplaceAll(m[3], ",", ""))
	}
	return 0
}

func detectInventoryTotals(html string, site config.SiteConfig) (detected, advertised int) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return 0, 0
	}
	selectors := append([]string{site.ListPage.TotalSelector}, site.Discovery.TotalHints...)
	for _, selector := range selectors {
		if selector != "" {
			label := strings.TrimSpace(doc.Find(selector).First().Text())
			if site.Name == config.NorthshoreSite {
				if m := northshoreTotal.FindStringSubmatch(label); m != nil {
					total := parsePositiveInt(strings.ReplaceAll(m[1], ",", ""))
					return total, total
				}
				return 0, 0
			}
			if site.Name == config.CRSSite {
				m := dealerCarSearchTotal.FindStringSubmatch(label)
				if m == nil {
					return 0, 0
				}
				total := parsePositiveInt(strings.ReplaceAll(m[3], ",", ""))
				return total, total
			}
			if site.RequireCompleteInventory {
				m := selectedCountRe.FindStringSubmatch(label)
				if m == nil { return 0, 0 }
				n := parsePositiveInt(strings.ReplaceAll(m[1], ",", ""))
				return n, n
			}
			if m := selectedResultsTotalRe.FindStringSubmatch(label); m != nil {
				n := parsePositiveInt(strings.ReplaceAll(m[1], ",", ""))
				return n, n
			}
			if n := parseTotalText(label); n > 0 {
				return n, n
			}
		}
	}

	if n := carsForSaleTotal(doc); n > 0 {
		return n, n
	}
	pageText := doc.Text()
	detected = parseTotalText(pageText)
	// Use general page text for the existing paging heuristic. For a partial
	// upload decision, require explicitly labelled inventory or provider data.
	if match := explicitInventoryTotalTextRe.FindStringSubmatch(pageText); len(match) == 2 {
		advertised = parsePositiveInt(strings.ReplaceAll(match[1], ",", ""))
	} else if match := inventoryAvailableTextRe.FindStringSubmatch(pageText); len(match) == 2 {
		advertised = parsePositiveInt(strings.ReplaceAll(match[1], ",", ""))
	}
	for _, raw := range []string{
		doc.Find("#ds-inventory-model").First().AttrOr("data-results-total", "0"),
		doc.Find("input.data-inventory-total-records").First().AttrOr("value", "0"),
	} {
		if n := parsePositiveInt(raw); n > 0 {
			if detected == 0 {
				detected = n
			}
			return detected, n
		}
	}
	return detected, advertised
}

func parseTotalText(text string) int {
	m := inventoryTotalTextRe.FindStringSubmatch(text)
	if len(m) >= 2 {
		return parsePositiveInt(strings.ReplaceAll(m[1], ",", ""))
	}
	m = inventoryAvailableTextRe.FindStringSubmatch(text)
	if len(m) >= 2 {
		return parsePositiveInt(strings.ReplaceAll(m[1], ",", ""))
	}
	return 0
}

func extractNextPageURLs(pageURL, html string, site config.SiteConfig) []string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil
	}
	if site.Name == config.NorthshoreSite {
		return northshoreNextPage(pageURL, doc, site.ListPage.Pagination.NextSelector)
	}
	if site.Name == config.CRSSite {
		// Only the first pager is needed to enumerate every page. Ignore
		// unrelated links and avoid expanding an unbounded pager.
		m := dealerCarSearchTotal.FindStringSubmatch(strings.TrimSpace(doc.Find(site.ListPage.TotalSelector).First().Text()))
		if m == nil || m[1] != "1" || parsePositiveInt(m[2]) > 200 {
			return nil
		}
		return extractDealerCarSearchPageURLs(pageURL, doc)
	}
	if site.DealerCarSearchGrid {
		// Unrelated links and last-page back links may also contain ?page=.
		return extractDealerCarSearchPageURLs(pageURL, doc)
	}
	if site.Name == mesaSite {
		// Locale switchers carry the same page and lot parameters. Only
		// follow the English Mesa pager, never a translation or another lot.
		current, err := url.Parse(pageURL)
		if err != nil {
			return nil
		}
		query := current.Query()
		query.Set("location", "cactus-jacks-auto-mesa")
		var pages []string
		doc.Find("a[data-listing='page'][href]").Each(func(_ int, a *goquery.Selection) {
			link, err := url.Parse(a.AttrOr("href", ""))
			if err != nil || link.Path != "/inventory/" || link.Query().Get("location") != "cactus-jacks-auto-mesa" {
				return
			}
			if n := parsePositiveInt(link.Query().Get("page")); n > 1 {
				query.Set("page", strconv.Itoa(n))
				pages = append(pages, "https://www.cactusjacksauto.com/inventory/?"+query.Encode())
			}
		})
		return pages
	}
	if site.Name == choiceAutoSite {
		// Elementor emits a next URL even on the final page.
		anchor := doc.Find(".e-load-more-anchor").First()
		current := parsePositiveInt(anchor.AttrOr("data-page", ""))
		last := parsePositiveInt(anchor.AttrOr("data-max-page", ""))
		if current > 0 && current < last {
			source, err := url.Parse(pageURL)
			if err != nil {
				return nil
			}
			next := url.URL{Scheme: "https", Host: "choiceautout.com", Path: fmt.Sprintf("/listing/page/%d/", current+1), RawQuery: source.RawQuery}
			return []string{next.String()}
		}
		return nil
	}
	selectors := []string{}
	if site.ListPage.Pagination.NextSelector != "" {
		selectors = append(selectors, site.ListPage.Pagination.NextSelector)
	}
	selectors = append(selectors,
		"link[rel='next']",
		"a[rel='next']",
		"a[aria-label='Next']",
		"a[aria-label='next']",
		"nav[class*='pagination'] a[href]",
		"ul[class*='pagination'] a[href]",
		"ul[class*='page'] a[href]",
		// Container-agnostic: Dealer eProcess wraps its pager in
		// <div class="search-pagination"> around an unclassed <ul>, so the
		// element-specific selectors above miss every page link. The href filter
		// and same-host check below keep this from pulling in stray links.
		"[class*='pagination'] a[href]",
		"a[class*='next'][href]",
		"a[href*='/page/']",
		"a[href*='page=']",
	)
	seen := map[string]struct{}{}
	out := make([]string, 0, 4)
	for _, sel := range selectors {
		doc.Find(sel).Each(func(_ int, s *goquery.Selection) {
			href, ok := s.Attr("href")
			if !ok || strings.TrimSpace(href) == "" {
				return
			}
			abs := absolutize(pageURL, href)
			if abs == "" {
				return
			}
			if _, ok := seen[abs]; ok {
				return
			}
			if !sameHost(pageURL, abs) {
				return
			}
			// keep only likely inventory/pagination links; avoid category/filter and media links
			if !looksLikePaginationOrInventoryURL(abs) {
				return
			}
			// a bare link back to the current listing path (no query) is a JS-driven
			// "Next" button, not a real next page — following it just re-fetches page 1
			if isBareSelfLink(pageURL, abs) {
				return
			}
			seen[abs] = struct{}{}
			out = append(out, abs)
		})
	}
	for _, next := range extractDealerSyncPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractPageNumberParamURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractDealerCarSearchPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractDealerEProcessPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractDealrPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractBlazorPagingPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractNumberedPageURLs(pageURL, doc) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractNextDataPageURLs(pageURL, html) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	for _, next := range extractDealerDotComPageURLs(pageURL, html) {
		if _, ok := seen[next]; ok {
			continue
		}
		seen[next] = struct{}{}
		out = append(out, next)
	}
	return out
}

var dealerCarSearchTotal = regexp.MustCompile(`(?i)^page:\s*(\d+)\s+of\s+(\d+)\s*\(([0-9,]+) vehicles?\)$`)

// Check every pager and count raw cards before deduplication. Otherwise a
// repeated card or a changing result set can hide a missing vehicle.
func validateCRSPages(pages []scrapedPageHTML, site config.SiteConfig, total int) error {
	cards := 0
	for i, page := range pages {
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(page.html))
		if err != nil {
			return err
		}
		label := strings.TrimSpace(doc.Find(site.ListPage.TotalSelector).First().Text())
		m := dealerCarSearchTotal.FindStringSubmatch(label)
		if m == nil || parsePositiveInt(m[1]) != i+1 || parsePositiveInt(m[2]) != len(pages) ||
			parsePositiveInt(strings.ReplaceAll(m[3], ",", "")) != total {
			return fmt.Errorf("inconsistent CRS inventory pagination on page %d", i+1)
		}
		count := doc.Find(site.ListPage.CardSelector).Length()
		if count == 0 {
			return fmt.Errorf("CRS inventory page %d returned no vehicle cards", i+1)
		}
		cards += count
	}
	if total == 0 || cards != total {
		return fmt.Errorf("expected %d CRS vehicles, found %d cards", total, cards)
	}
	return nil
}

// No anchoring \b on either side: goquery .Text() concatenates sibling nodes
// without whitespace, so the widget text arrives as "PrevPage: 1 of 3Next" and
// a word boundary would fail against both the preceding and following labels.
// The optional colon covers DealerCarSearch's "Page: 1 of 6" phrasing.
var pageXofYRe = regexp.MustCompile(`(?i)page\s*:?\s*(\d+)\s+of\s+(\d+)`)

// extractPageNumberParamURLs handles DealerCenter/carsforsale-platform dealer
// sites whose pagination is a JS form POST with no crawlable page hrefs. The
// pagination widget shows "Page X of Y" and the server also accepts GET
// ?PageNumber=N, so we synthesize every remaining page URL from that text.
// Emitting all pages (not just the next) means one bad fetch can't halt the
// walk — the site sometimes ignores PageNumber and re-serves page 1.
func extractPageNumberParamURLs(pageURL string, doc *goquery.Document) []string {
	// Only for widgets with no crawlable page hrefs. When the pagination widget
	// renders real numbered links (DealerCenter's DWS widget uses ?page_no=N
	// anchors), the numbered-link walker covers every page and each synthesized
	// ?PageNumber URL would just be fetched, re-serve page 1, and be discarded
	// by the requested-vs-served guard — two wasted fetches per page.
	crawlable := 0
	doc.Find("[class*='pagination'] a[href]").Each(func(_ int, s *goquery.Selection) {
		if parsePositiveInt(strings.TrimSpace(s.Text())) > 0 {
			crawlable++
		}
	})
	if crawlable >= 2 {
		return nil
	}
	pagText := doc.Find("[class*='pagination']").Text()
	m := pageXofYRe.FindStringSubmatch(pagText)
	if len(m) < 3 {
		return nil
	}
	cur := parsePositiveInt(m[1])
	total := parsePositiveInt(m[2])
	if cur <= 0 || total <= 1 || cur >= total {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	// Changing from 15 cards on page one to 100 on page two skips 16–100.
	// Use the actual page size only when the reported total and pager agree.
	pageSize := "100"
	if cards := doc.Find("li.vehicle-snapshot").Length(); cards > 0 {
		if n := carsForSaleTotal(doc); n > 0 && (n+cards-1)/cards == total {
			pageSize = strconv.Itoa(cards)
		}
	}
	out := make([]string, 0, total-cur)
	for p := cur + 1; p <= total; p++ {
		next := *u
		q := next.Query()
		q.Set("PageNumber", strconv.Itoa(p))
		// The platform's own invSize() script rewrites any URL lacking PageSize
		// via location.replace(url+"?PageSize=100"), mangling ?PageNumber=N into
		// a malformed double-? URL that resets to page 1 when rendered in a
		// browser. Including PageSize keeps that script inert.
		if q.Get("PageSize") == "" {
			q.Set("PageSize", pageSize)
		}
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// "Showing 1 - 24 of 48 Results" on the newer CarsForSale Blazor theme
// (maxummotorsaz.com). goquery .Text() may glue siblings, so no \b anchors.
var blazorShowingRe = regexp.MustCompile(`(?i)showing\s*(\d+)\s*-\s*(\d+)\s*of\s*(\d+)`)

// extractBlazorPagingPageURLs handles the newer CarsForSale Blazor theme whose
// pager (div[data-role='pager']) renders numbered items with NO hrefs — clicks
// navigate to GET ?Paging.Page=N, which the server honors directly. Synthesize
// every remaining page from the "Showing X - Y of Z Results" summary.
func extractBlazorPagingPageURLs(pageURL string, doc *goquery.Document) []string {
	pager := doc.Find("[data-role='pager']")
	if pager.Length() == 0 {
		return nil
	}
	// Stand down when the pager has real numbered links — the generic walkers
	// already cover those.
	crawlable := 0
	pager.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
		if parsePositiveInt(strings.TrimSpace(s.Text())) > 0 {
			crawlable++
		}
	})
	if crawlable >= 2 {
		return nil
	}
	m := blazorShowingRe.FindStringSubmatch(pager.First().Text())
	if len(m) < 4 {
		return nil
	}
	first, last, total := parsePositiveInt(m[1]), parsePositiveInt(m[2]), parsePositiveInt(m[3])
	pageSize := last - first + 1
	if first <= 0 || pageSize <= 0 || total <= last {
		return nil
	}
	cur := (first-1)/pageSize + 1
	totalPages := (total + pageSize - 1) / pageSize
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	out := make([]string, 0, totalPages-cur)
	for p := cur + 1; p <= totalPages; p++ {
		next := *u
		q := next.Query()
		q.Set("Paging.Page", strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// extractDealrPageURLs handles Dealr (dealrcloud.com) sites. Their pager is
// <ul class="pagination" dealr-pagination="6"> whose page numbers are
// <a dealr-pagination-target="N"> with no href — nothing crawlable — but the
// server honors a plain ?page=N GET. The attribute carries the page count, so
// synthesize every remaining page from it.
func extractDealrPageURLs(pageURL string, doc *goquery.Document) []string {
	pager := doc.Find("[dealr-pagination]").First()
	if pager.Length() == 0 {
		return nil
	}
	total := parsePositiveInt(strings.TrimSpace(pager.AttrOr("dealr-pagination", "")))
	if total <= 1 {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	cur := 1
	if v := parsePositiveInt(strings.TrimSpace(u.Query().Get("page"))); v > 0 {
		cur = v
	}
	if cur >= total {
		return nil
	}
	out := make([]string, 0, total-cur)
	for p := cur + 1; p <= total; p++ {
		next := *u
		q := next.Query()
		q.Set("page", strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// extractNextDataPageURLs handles Next.js inventory pages whose paging is done
// client-side, so the server HTML carries no page links at all (primemotorco:
// 148 vehicles, 8 pages of 20, and not one ?page= href). The __NEXT_DATA__ blob
// states page/pageCount, and the server honors a plain ?page=N GET, so
// synthesize every remaining page from it.
func extractNextDataPageURLs(pageURL, html string) []string {
	const marker = `<script id="__NEXT_DATA__" type="application/json">`
	start := strings.Index(html, marker)
	if start == -1 {
		return nil
	}
	start += len(marker)
	end := strings.Index(html[start:], `</script>`)
	if end == -1 {
		return nil
	}
	var root struct {
		Props struct {
			PageProps struct {
				Page      int `json:"page"`
				PageCount int `json:"pageCount"`
				// Some Next.js storefronts (drivenmotion.com) ship no pageCount
				// at all — only a grand total and one page of results — so the
				// page count has to be derived from those instead.
				Inventory struct {
					Meta struct {
						Total int `json:"total"`
					} `json:"meta"`
					Results []json.RawMessage `json:"results"`
				} `json:"inventory"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if err := json.Unmarshal([]byte(html[start:start+end]), &root); err != nil {
		return nil
	}
	total := root.Props.PageProps.PageCount
	if total <= 0 {
		if perPage := len(root.Props.PageProps.Inventory.Results); perPage > 0 {
			if grand := root.Props.PageProps.Inventory.Meta.Total; grand > perPage {
				total = (grand + perPage - 1) / perPage
			}
		}
	}
	cur := root.Props.PageProps.Page
	if cur <= 0 {
		cur = 1
	}
	if total <= 1 || cur >= total || total > 500 {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	// Prefer the requested URL's own ?page= so a later page does not re-emit
	// the pages already walked.
	if v := parsePositiveInt(strings.TrimSpace(u.Query().Get("page"))); v > 0 {
		cur = v
	}
	out := make([]string, 0, total-cur)
	for p := cur + 1; p <= total; p++ {
		next := *u
		q := next.Query()
		q.Set("page", strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// extractDealerEProcessPageURLs handles Dealer eProcess "carbon" SRPs
// (autosensenh.com). Older eProcess themes render real ?p=N anchors, but the
// carbon pager is a text input plus two arrow <div>s driven by JS, so there is
// nothing crawlable. The page count sits in .pagination_settings__page_count
// and the current page in the input's value attribute, and the server honors a
// plain ?p=N GET — so synthesize every remaining page from those.
//
// Emitting all remaining pages (not just the next) keeps one bad fetch from
// halting the walk, matching the other synthesizing walkers here.
func extractDealerEProcessPageURLs(pageURL string, doc *goquery.Document) []string {
	count := doc.Find(".pagination_settings__page_count").First()
	if count.Length() == 0 {
		return nil
	}
	total := parsePositiveInt(strings.TrimSpace(count.Text()))
	if total <= 1 {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	// Prefer the requested URL's own ?p= — the widget input always renders the
	// page the server served, but the URL is what the walk is anchored on.
	cur := parsePositiveInt(strings.TrimSpace(u.Query().Get("p")))
	if cur <= 0 {
		cur = parsePositiveInt(strings.TrimSpace(doc.Find("input.pagination_settings__input").First().AttrOr("value", "")))
	}
	if cur <= 0 {
		cur = 1
	}
	if cur >= total {
		return nil
	}
	out := make([]string, 0, total-cur)
	for p := cur + 1; p <= total; p++ {
		next := *u
		q := next.Query()
		q.Set("p", strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// extractDealerCarSearchPageURLs handles DealerCarSearch dealer sites (i08r_*
// markup). Their pager is a <button onClick="changePage(this)"> that sets a
// hidden #PageNumber and re-submits the filter form, so there are no crawlable
// hrefs. The widget shows "Page: X of Y" and the server accepts a plain GET,
// but note the query param is ?page=N — unlike the DealerCenter platform above,
// this one silently ignores ?PageNumber=N and re-serves page 1.
//
// Emitting every remaining page (not just the next) keeps one bad fetch from
// halting the walk, matching extractPageNumberParamURLs.
func extractDealerCarSearchPageURLs(pageURL string, doc *goquery.Document) []string {
	pager := doc.Find("[class*='pager-summary'], .i08r_pager")
	if pager.Length() == 0 {
		return nil
	}
	m := pageXofYRe.FindStringSubmatch(pager.First().Text())
	if len(m) < 3 {
		return nil
	}
	cur := parsePositiveInt(m[1])
	total := parsePositiveInt(m[2])
	if cur <= 0 || total <= 1 || cur >= total {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	out := make([]string, 0, total-cur)
	for p := cur + 1; p <= total; p++ {
		next := *u
		q := next.Query()
		q.Set("page", strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// extractNumberedPageURLs handles the common case of a numbered pagination
// widget using a ?page=N query param. Widgets elide the middle ("1 2 3 … 20"),
// so following only the rendered links can strand whole pages; the highest
// linked number is the page count, and every page in between is synthesized.
//
// Only the query form is handled here — /page/N path links are already followed
// directly by the selector sweep above.
func extractNumberedPageURLs(pageURL string, doc *goquery.Document) []string {
	highest := 0
	template := ""
	param := ""
	linked := map[int]struct{}{}
	doc.Find("[class*='pagination'] a[href], [class*='pager'] a[href]").Each(func(_ int, s *goquery.Selection) {
		href, ok := s.Attr("href")
		if !ok {
			return
		}
		m := pageQueryParamRe.FindStringSubmatch(href)
		if len(m) < 3 {
			return
		}
		// Reuse the widget's own parameter name: writing "page" onto an
		// eProcess "?p=2" link yields "?p=2&page=6", which re-serves page 2.
		if param == "" {
			param = strings.ToLower(m[1])
		}
		abs := absolutize(pageURL, href)
		if abs == "" || !sameHost(pageURL, abs) {
			return
		}
		// Build on the widget's own URL form, not the requested one: these sites
		// canonicalize to a filtered path ("/inventory" -> "/inventory/new/ford?
		// instock=true&...").
		if template == "" {
			template = abs
		}
		n := parsePositiveInt(m[2])
		if n <= 0 {
			return
		}
		linked[n] = struct{}{}
		if n > highest {
			highest = n
		}
	})
	if highest <= 1 || highest > 500 {
		return nil
	}
	if template == "" {
		template = pageURL
	}
	if param == "" {
		param = "page"
	}
	u, err := url.Parse(template)
	if err != nil {
		return nil
	}
	// Skip when already on a numbered page: the first page's widget links the
	// last page, so the full set is synthesized once and re-deriving it from a
	// later page would only repeat work.
	if cur, err := url.Parse(pageURL); err == nil && parsePositiveInt(cur.Query().Get(param)) > 1 {
		return nil
	}
	// Only the elided numbers are synthesized. The rendered links are already
	// queued verbatim by the selector sweep, and url.Values.Encode reorders the
	// query — so re-emitting them would not string-match, and the duplicates
	// would consume the maxPages budget instead of reaching real pages.
	out := make([]string, 0, highest-1)
	for p := 2; p <= highest; p++ {
		if _, ok := linked[p]; ok {
			continue
		}
		next := *u
		q := next.Query()
		q.Set(param, strconv.Itoa(p))
		next.RawQuery = q.Encode()
		out = append(out, next.String())
	}
	return out
}

// Dealer eProcess numbers its pages ?p=N rather than ?page=N; without it the
// elided middle of a "1 2 3 4 5 … 25" widget is never synthesized and the walk
// stops at the six rendered links. Anchored on the separator so it cannot match
// some other parameter ending in "p", matching looksLikePaginationOrInventoryURL.
var pageQueryParamRe = regexp.MustCompile(`(?i)[?&](page|p)=(\d+)`)

// pageNumberParam returns the PageNumber query value of a URL, 0 if absent.
func pageNumberParam(rawURL string) int {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	if n := parsePositiveInt(u.Query().Get("PageNumber")); n > 0 {
		return n
	}
	return parsePositiveInt(u.Query().Get("page"))
}

// currentPageFromHTML reads the "Page X of Y" widget, 0 if not present.
func currentPageFromHTML(html string) int {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return 0
	}
	m := pageXofYRe.FindStringSubmatch(doc.Find("[class*='pagination'], [class*='pager']").Text())
	if len(m) < 3 {
		return 0
	}
	return parsePositiveInt(m[1])
}

func extractDealerSyncPageURLs(pageURL string, doc *goquery.Document) []string {
	model := doc.Find("#ds-inventory-model").First()
	if model.Length() == 0 {
		return nil
	}
	total := parsePositiveInt(model.AttrOr("data-results-total", "0"))
	count := parsePositiveInt(model.AttrOr("data-results-count", "0"))
	if total <= 0 || count <= 0 || total <= count {
		return nil
	}

	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	q := u.Query()
	aiPage := parsePositiveInt(q.Get("ai_page"))
	maxPage := (total + count - 1) / count
	next := aiPage + 1
	if next >= maxPage {
		return nil
	}
	q.Set("ai_page", strconv.Itoa(next))
	u.RawQuery = q.Encode()
	return []string{u.String()}
}

func inferDealerSyncPageCount(html string) int {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return 0
	}
	model := doc.Find("#ds-inventory-model").First()
	if model.Length() == 0 {
		return 0
	}
	total := parsePositiveInt(model.AttrOr("data-results-total", "0"))
	count := parsePositiveInt(model.AttrOr("data-results-count", "0"))
	if total <= 0 || count <= 0 {
		return 0
	}
	pages := (total + count - 1) / count
	if pages < 1 {
		return 1
	}
	return pages
}

func inferDealerSyncFallbackURLs(pageURL, html string, remaining int) []string {
	if remaining <= 0 {
		return nil
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil
	}
	model := doc.Find("#ds-inventory-model").First()
	if model.Length() == 0 {
		return nil
	}
	total := parsePositiveInt(model.AttrOr("data-results-total", "0"))
	count := parsePositiveInt(model.AttrOr("data-results-count", "0"))
	if total <= 0 || count <= 0 || total <= count {
		return nil
	}
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil
	}
	q := u.Query()
	curPage := parsePositiveInt(q.Get("ai_page"))
	totalPages := (total + count - 1) / count
	if totalPages <= 1 {
		return nil
	}
	out := make([]string, 0, remaining)
	for p := curPage + 1; p < totalPages && len(out) < remaining; p++ {
		next := *u
		nq := next.Query()
		nq.Set("ai_page", strconv.Itoa(p))
		next.RawQuery = nq.Encode()
		out = append(out, next.String())
	}
	return out
}

func parsePositiveInt(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func looksLikePaginationOrInventoryURL(u string) bool {
	l := strings.ToLower(u)
	if strings.Contains(l, "/vehicle-details/") {
		return false
	}
	return strings.Contains(l, "/page/") ||
		strings.Contains(l, "page=") ||
		// offset/limit paging (DealerFire and friends) — the link is already
		// scoped to a pagination selector, so this cannot pull in stray URLs
		strings.Contains(l, "offset=") ||
		strings.Contains(l, "pagenum=") ||
		strings.Contains(l, "pagesize=") ||
		// Dealer eProcess pages with a bare ?p=N. Anchored on the separator so
		// this cannot match some other parameter ending in "p"; like offset=
		// above, the link is already scoped to a pagination selector.
		strings.Contains(l, "?p=") ||
		strings.Contains(l, "&p=") ||
		strings.Contains(l, "/inventory") ||
		strings.Contains(l, "/used-cars") ||
		strings.Contains(l, "/cars-for-sale")
}

func isBareSelfLink(pageURL, candidate string) bool {
	cu, err := url.Parse(candidate)
	if err != nil || cu.RawQuery != "" {
		return false
	}
	pu, err := url.Parse(pageURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.Trim(cu.EscapedPath(), "/"), strings.Trim(pu.EscapedPath(), "/"))
}

func sameHost(baseURL, candidate string) bool {
	bu, berr := url.Parse(baseURL)
	cu, cerr := url.Parse(candidate)
	if berr != nil || cerr != nil {
		return true
	}
	return strings.EqualFold(bu.Hostname(), cu.Hostname())
}

// IsBotProtectionFailure reports whether scrape errors indicate the host is
// bot-blocked (DataDome challenge, 403/500 block, all bypass strategies failed)
// rather than a scraping/parsing problem.
func IsBotProtectionFailure(errs []model.StructuredError) bool {
	for _, e := range errs {
		if e.Code != "SCRAPE_RENDER_FAILED" && e.Code != "PAGINATION_FETCH_FAILED" {
			continue
		}
		msg := strings.ToLower(e.Message)
		if strings.Contains(msg, "datadome") ||
			strings.Contains(msg, "captcha-delivery") ||
			strings.Contains(msg, "blocked") ||
			strings.Contains(msg, "all strategies failed") {
			return true
		}
	}
	return false
}

func isTimeoutLikeErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "deadline exceeded") ||
		strings.Contains(s, "client.timeout") ||
		strings.Contains(s, "timeout") ||
		strings.Contains(s, "temporary") ||
		strings.Contains(s, "connection reset") ||
		strings.Contains(s, "eof")
}

func (s Service) ScrapeOnceRaw(ctx context.Context, sourceURL string, site config.SiteConfig) (result RunResult) {
    ctx, diagnostics := WithDiagnostics(ctx)
    defer func(){result.Diagnostics=diagnostics.Snapshot()}()
	sourceURL = config.InventoryListingURL(sourceURL)
	var html string
	var fetchErr error

	if s.Browser != nil {
		h, err := s.Browser.Render(ctx, sourceURL, site)
		if err == nil {
			html = h
		}
	}
	if html != "" {
		fetchErr = nil
	} else {
		fetchErr = Retry(ctx, 1, func() error {
			if uf, ok := s.Fetcher.(unsafeFetcher); ok {
				h, err := uf.FetchUnsafe(ctx, sourceURL)
				if err != nil {
					return err
				}
				html = h
				return nil
			}
			h, err := s.Fetcher.Fetch(ctx, sourceURL)
			if err != nil {
				return err
			}
			html = h
			return nil
		})
	}
	if fetchErr != nil {
		return RunResult{Errors: []model.StructuredError{{Code: "SCRAPE_RENDER_FAILED", Message: fetchErr.Error()}}}
	}

	allItems := make([]model.InventoryItem, 0)
	errs := make([]model.StructuredError, 0)
	haveStructuredItems := false
	for _, ex := range s.Extractors {
		if _, isRegex := ex.(RegexExtractor); isRegex && haveStructuredItems {
			continue
		}
		items, e := ex.Extract(ctx, html, sourceURL, site)
		if len(items) > 0 {
			if _, isRegex := ex.(RegexExtractor); !isRegex {
				haveStructuredItems = true
			}
		}
		allItems = append(allItems, items...)
		errs = append(errs, e...)
	}
	for i := range allItems {
		allItems[i] = NormalizeItem(sourceURL, allItems[i])
		allItems[i] = applyItemAliases(allItems[i], "", sourceURL)
	}
	allItems = Dedupe(allItems)

	if len(allItems) > 0 {
		filteredErrs := make([]model.StructuredError, 0, len(errs))
		for _, e := range errs {
			if e.Code == "FALLBACK_EMPTY" {
				continue
			}
			filteredErrs = append(filteredErrs, e)
		}
		errs = filteredErrs
	}
	if len(allItems) == 0 {
		errs = append(errs, model.StructuredError{Code: "NO_ITEMS", Message: fmt.Sprintf("no inventory found for %s", sourceURL)})
	}
	return RunResult{Items: allItems, Errors: errs}
}

func applyItemAliases(item model.InventoryItem, dealershipID, sourceURL string) model.InventoryItem {
	if item.Stock == "" {
		item.Stock = item.StockID
	}
	if item.Website == "" {
		item.Website = sourceURL
	}
	if item.DealerID == "" {
		item.DealerID = dealershipID
	}
	if len(item.PhotoURLs) == 0 {
		item.PhotoURLs = item.Images
	}
	if item.VehicleListPrice == "" {
		item.VehicleListPrice = item.Price
	}
	if item.Style == "" {
		item.Style = inferStyle(item.Title)
	}
	return item
}

func inferStyle(title string) string {
	t := strings.TrimSpace(strings.ToLower(title))
	switch {
	case strings.Contains(t, "sedan"):
		return "sedan"
	case strings.Contains(t, "coupe"):
		return "coupe"
	case strings.Contains(t, "hatch"):
		return "hatchback"
	case strings.Contains(t, "truck"), strings.Contains(t, "pickup"):
		return "truck"
	case strings.Contains(t, "suv"), strings.Contains(t, "crossover"):
		return "suv"
	case strings.Contains(t, "van"), strings.Contains(t, "minivan"):
		return "van"
	default:
		return ""
	}
}
