// Single-source Windows client. TapToSign appends the signed assignment at download.
package main

import (
    "bufio"
    "bytes"
    "context"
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
}

func readAssignment() (assignment, error) {
    var a assignment
    path, err := os.Executable()
    if err != nil { return a, err }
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
    return a, nil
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

func run(ctx context.Context) error {
    a, err := readAssignment()
    if err != nil { return err }
    var job struct {
        URL string
        DealershipID string
        Site config.SiteConfig
    }
    if err := a.request(ctx, nil, &job); err != nil { return err }
    source, err := url.Parse(job.URL)
    if err != nil || source.Hostname() == "" || source.User != nil || (source.Scheme != "https" && source.Scheme != "http") {
        return errors.New("Invalid inventory URL. Check Scrape Settings.")
    }
    fmt.Println("Reading", source.Hostname()+source.EscapedPath())
    // CarsForSale defaults to including sold cars. Keep the configured source
    // for storage while enforcing SNB's available-only listing filter.
    if strings.TrimPrefix(strings.ToLower(source.Hostname()), "www.") == "snbmotors.com" && strings.TrimRight(source.Path, "/") == "/cars-for-sale" {
        q := source.Query()
        q.Set("SoldStatus", "AvailableVehicles")
        source.RawQuery = q.Encode()
    }
    browser, closeBrowser := scrape.NewChromeBrowser(true)
    defer closeBrowser()
    fetcher := scrape.NewHTTPFetcherWithTimeout(30*time.Second)
    engine := scrape.Service{
        Browser: browser, Fetcher: fetcher, Concurrency: 4,
        DetailFetcher: scrape.HTMLDetailFetcher{Fetcher: fetcher, Browser: browser, ImageSizes: scrape.NewImageSizeCache()},
        Extractors: []scrape.Extractor{scrape.LoopHTMLExtractor{}, scrape.DOMExtractor{}, scrape.NextDataExtractor{}, scrape.RegexExtractor{}},
    }
    result := engine.ScrapeOnceWithOptions(ctx, source.String(), job.Site, scrape.Options{
        SourceURL: job.URL, DealershipID: job.DealershipID,
        Progress: func(p scrape.Progress) { fmt.Printf("%s  (%d)\n", p.Stage, p.TotalItems) },
    })
    if ctx.Err() != nil { return ctx.Err() }
    if len(result.Errors) > 0 { return fmt.Errorf("Incomplete scrape (%s). Nothing uploaded.", result.Errors[0].Code) }
    count := model.ScrapedInventoryCount(result.Items)
    if count == 0 || result.AdvertisedTotal > count {
        return fmt.Errorf("Empty or incomplete inventory (%d vehicles). Nothing uploaded.", count)
    }
    for _, item := range result.Items {
        if strings.TrimSpace(item.StockID) == "" && strings.TrimSpace(item.Stock) == "" {
            return errors.New("A vehicle is missing its stock number. Nothing uploaded.")
        }
    }
    fmt.Printf("Uploading %d vehicles...\n", len(result.Items))
    var receipt struct { CachedItems int }
    if err := a.request(ctx, result.Items, &receipt); err != nil { return err }
    if receipt.CachedItems != len(result.Items) { return errors.New("Inventory Getter did not confirm the full upload.") }
    fmt.Printf("Inventory Getter saved %d vehicles.\n", receipt.CachedItems)
    return nil
}

func main() {
    fmt.Println("TapToSign Inventory Getter")
    ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
    err := run(ctx)
    cancel()
    if err != nil { fmt.Println("Error:", err) }
    fmt.Println("Press Enter to close.")
    bufio.NewReader(os.Stdin).ReadString('\n')
    if err != nil { os.Exit(1) }
}
