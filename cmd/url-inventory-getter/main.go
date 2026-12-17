//go:build windows || getter_test

// Windows client. TapToSign appends the signed assignments at download.
package main

import (
    "bytes"
    "context"
    "encoding/base64"
    "encoding/binary"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "net/http"
    "net/url"
    "os"
    "regexp"
    "strings"
    "time"

    "github.com/drewlesueur/tts-inventory-getter/internal/config"
    "github.com/drewlesueur/tts-inventory-getter/internal/model"
    "github.com/drewlesueur/tts-inventory-getter/internal/scrape"
)

const marker = "TTS-URL-GETTER-1"

type assignment struct {
    Origin string
    Token string
    // The download service checks this JSON field tag in the compiled
    // template before advertising support for a second assignment.
    SecondaryToken string `json:"secondaryToken,omitempty"`
    secondarySource string
    source, dealer string
}

func readAssignment() (assignment, error) {
    var a assignment
    path, err := os.Executable()
    if err != nil { return a, err }
    return readAssignmentFile(path)
}

func readAssignmentFile(path string) (assignment, error) {
    var a assignment
    f, err := os.Open(path)
    if err != nil { return a, err }
    defer f.Close()
    invalid := errors.New("Download this app again from TapToSign Inventory Settings.")
    var tail [4+len(marker)]byte
    offset, err := f.Seek(-int64(len(tail)), io.SeekEnd)
    if err != nil { return a, invalid }
    if _, err = io.ReadFull(f, tail[:]); err != nil || string(tail[4:]) != marker { return a, invalid }
    n := int64(binary.LittleEndian.Uint32(tail[:4]))
    if n <= 0 || n > 32768 || n > offset { return a, invalid }
    if json.NewDecoder(io.NewSectionReader(f, offset-n, n)).Decode(&a) != nil ||
        !regexp.MustCompile(`^https://(([a-z0-9-]+\.)*taptosign\.com|(i|t|k|kr)[0-9]+\.tts\.devtracker\.ai)$`).MatchString(a.Origin) || a.Token == "" {
        return a, invalid
    }
    // Each page has an independent signed grant. The relay authenticates
    // the grant and checks the saved page before both configuration and upload.
    a.source, a.dealer = assignmentScope(a.Token, a.Origin)
    if a.source == "" { return a, invalid }
    if a.SecondaryToken != "" {
        source, dealer := assignmentScope(a.SecondaryToken, a.Origin)
        if source == "" || source == a.source || dealer != a.dealer { return a, invalid }
        a.secondarySource = source
    }
    return a, nil
}

func assignmentScope(token, origin string) (string, string) {
    payload, _, ok := strings.Cut(token, ".")
    raw, err := base64.RawURLEncoding.DecodeString(payload)
    var grant struct { Source, Dealer, Origin string }
    if !ok || err != nil || json.Unmarshal(raw, &grant) != nil || grant.Origin != origin || grant.Dealer == "" {
        return "", ""
    }
    return grant.Source, grant.Dealer
}

func (a assignment) request(ctx context.Context, items []model.InventoryItem, result any) error {
    data, err := json.Marshal(items)
    if err != nil { return err }
    req, err := http.NewRequestWithContext(ctx, "POST", a.Origin+"/windowsInventoryRelay", bytes.NewReader(data))
    if err != nil { return err }
    req.Header.Set("Content-Type", "application/json")
    req.Header.Set("Authorization", "Bearer "+a.Token)
    client := http.Client{Timeout: 2*time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
    resp, err := client.Do(req)
    if err != nil { return err }
    defer resp.Body.Close()
    if resp.StatusCode != 200 {
        message, _ := io.ReadAll(io.LimitReader(resp.Body, 240))
        return fmt.Errorf("TapToSign returned %s. %s", resp.Status, strings.TrimSpace(string(message)))
    }
    return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
}

func (a assignment) pull(ctx context.Context, report func(string)) error {
    return a.pullWithFetcher(ctx, report, scrape.NewHTTPFetcherWithTimeout(30*time.Second))
}

func (a assignment) pullWithFetcher(ctx context.Context, report func(string), fetcher scrape.Fetcher) error {
    pages := []assignment{a}
    if a.SecondaryToken != "" {
        pages = append(pages, assignment{Origin:a.Origin, Token:a.SecondaryToken, source:a.secondarySource, dealer:a.dealer})
    }
    var results []string
    failed := false
    for i, page := range pages {
        prefix := fmt.Sprintf("Page %d of %d: ", i+1, len(pages))
        status := func(text string) string { return prefix+text+"\r\n"+page.source }
        if ctx.Err() != nil {
            return errors.New(strings.Join(append(results, status("Not started. "+ctx.Err().Error())), "\r\n"))
        }
        report(status("Checking settings…"))
        pageCtx, cancel := context.WithTimeout(ctx, time.Hour)
        var latest string
        err := page.pullPage(pageCtx, fetcher, func(text string) {
            latest = status(text)
            report(latest)
        })
        cancel()
        if err != nil {
            if errors.Is(err, context.Canceled) {
                return errors.New(strings.Join(append(results, status("Pull stopped.")), "\r\n"))
            }
            failed = true
            latest = status("Failed. "+err.Error())
            report(latest)
        }
        results = append(results, latest)
    }
    summary := strings.Join(results, "\r\n")
    if failed { return errors.New(summary) }
    if len(pages) > 1 { report(summary) }
    return nil
}

func (a assignment) pullPage(ctx context.Context, fetcher scrape.Fetcher, report func(string)) error {
    var job struct {
        URL string
        DealershipID string
        Site config.SiteConfig
    }
    if err := a.request(ctx, nil, &job); err != nil { return err }
    if job.URL != a.source || job.DealershipID != a.dealer {
        return errors.New("Inventory assignment changed. Download a new copy from Scrape Settings.")
    }
    source, err := url.Parse(job.URL)
    if err != nil || source.Hostname() == "" || source.User != nil || (source.Scheme != "https" && source.Scheme != "http") {
        return errors.New("Invalid inventory URL. Check Scrape Settings.")
    }
    report("Reading " + source.Hostname() + "…")
    // CarsForSale defaults to including sold cars. Keep the configured source
    // for storage while enforcing SNB's available-only listing filter.
    if strings.TrimPrefix(strings.ToLower(source.Hostname()), "www.") == "snbmotors.com" && strings.TrimRight(source.Path, "/") == "/cars-for-sale" {
        q := source.Query()
        q.Set("SoldStatus", "AvailableVehicles")
        source.RawQuery = q.Encode()
    }
    browser, closeBrowser := scrape.NewChromeBrowser(true)
    defer closeBrowser()
    engine := scrape.Service{
        Browser: browser, Fetcher: fetcher, Concurrency: 4,
        DetailFetcher: scrape.HTMLDetailFetcher{Fetcher: fetcher, Browser: browser, ImageSizes: scrape.NewImageSizeCache()},
        Extractors: []scrape.Extractor{scrape.LoopHTMLExtractor{}, scrape.DOMExtractor{}, scrape.NextDataExtractor{}, scrape.RegexExtractor{}},
    }
    result := engine.ScrapeOnceWithOptions(ctx, source.String(), job.Site, scrape.Options{
        SourceURL: job.URL, DealershipID: job.DealershipID,
        Progress: func(p scrape.Progress) {
            switch p.Stage {
            case "list_fetched", "pages_collected":
                report(fmt.Sprintf("Reading inventory pages…  %d listings found", p.TotalItems))
            case "items_extracted", "items_limited", "items_deduped":
                report(fmt.Sprintf("Processing listings…  %d vehicles", p.TotalItems))
            case "details_progress":
                report(fmt.Sprintf("Checking vehicle details…  %d of %d pages checked", p.DetailsChecked, p.DetailsTotal))
            case "details_completed", "details_deduped", "completed":
                report(fmt.Sprintf("Validating inventory…  %d vehicles", p.TotalItems))
            }
        },
    })
    if ctx.Err() != nil { return ctx.Err() }
    count := model.ScrapedInventoryCount(result.Items)
    if len(result.Errors) > 0 {
        code := result.Errors[0].Code
        if count == 0 && (code == "INVALID_ITEMS_FILTERED" || code == "FALLBACK_EMPTY" || code == "NO_ITEMS") {
            return errors.New("No usable vehicle listings found. Nothing uploaded.")
        }
        return fmt.Errorf("Incomplete scrape (%s). Found %d vehicles. Nothing uploaded.", code, count)
    }
    if result.AdvertisedTotal > count {
        return fmt.Errorf("Found %d of %d vehicles. Nothing uploaded.", count, result.AdvertisedTotal)
    }
    if count == 0 {
        return fmt.Errorf("Empty or incomplete inventory (%d vehicles). Nothing uploaded.", count)
    }
    for _, item := range result.Items {
        if strings.TrimSpace(item.StockID) == "" && strings.TrimSpace(item.Stock) == "" {
            return errors.New("A vehicle is missing its stock number. Nothing uploaded.")
        }
    }
    if err := ctx.Err(); err != nil { return err }
    report(fmt.Sprintf("Uploading %d vehicles…", len(result.Items)))
    var receipt struct { CachedItems int; Upserted *bool }
    if err := a.request(ctx, result.Items, &receipt); err != nil {
        if errors.Is(err, context.Canceled) {
            return errors.New("Upload interrupted. Check TapToSign to see if it was received.")
        }
        return err
    }
    if receipt.CachedItems != len(result.Items) { return errors.New("Inventory Getter did not confirm the full upload.") }
    if receipt.Upserted != nil && !*receipt.Upserted {
        return errors.New("Upload cached, but TapToSign did not confirm the import.")
    }
    report(fmt.Sprintf("Saved %d vehicles to Inventory Getter at %s.", receipt.CachedItems, time.Now().Format("3:04 PM")))
    return nil
}
