//go:build windows || getter_test

package main

import (
    "context"
    "encoding/base64"
    "encoding/binary"
    "encoding/json"
    "fmt"
    "net/url"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "testing"
    "time"

    "github.com/drewlesueur/tts-inventory-getter/internal/config"
    "github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// Run with -tags getter_test on non-Windows hosts. GETTER_TEST_EXE can
// point to a cross-built template to exercise the actual overlay layout.
func TestDesktopPull(t *testing.T) {
    template := []byte("MZ")
    if path := os.Getenv("GETTER_TEST_EXE"); path != "" {
        var err error
        template, err = os.ReadFile(path)
        if err != nil { t.Fatal(err) }
    }
    const origin = "https://i15206.tts.devtracker.ai"
    urls := []string{"https://dealer.invalid/cars?page=101", "https://dealer.invalid/cars?page=202"}
    tokens := make([]string, 2)
    for i, source := range urls {
        raw, _ := json.Marshal(map[string]string{"Source":source,"Dealer":"fixture","Origin":origin})
        tokens[i] = base64.RawURLEncoding.EncodeToString(raw)+".fixture"
    }
    for _, tc := range []struct{name string; count, failConfig, failImport int}{
        {"legacy",1,-1,-1},{"both",2,-1,-1},{"stop on second",2,-1,-1},{"first unavailable",2,0,-1},{"second unavailable",2,1,-1},{"import not confirmed",2,-1,0},
    } {
        t.Run(tc.name, func(t *testing.T) {
            overlay := map[string]string{"origin":origin,"token":tokens[0]}
            if tc.count == 2 { overlay["secondaryToken"] = tokens[1] }
            footer, _ := json.Marshal(overlay)
            exe := append(template, footer...)
            exe = binary.LittleEndian.AppendUint32(exe, uint32(len(footer)))
            path := filepath.Join(t.TempDir(),"fixture.exe")
            if err := os.WriteFile(path, append(exe, marker...),0600); err != nil { t.Fatal(err) }
            a, err := readAssignmentFile(path)
            if err != nil { t.Fatal(err) }
            var calls, uploads []string
            relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                i := 0
                if r.Header.Get("Authorization") == "Bearer "+tokens[1] { i = 1 }
                if r.Header.Get("Authorization") != "Bearer "+tokens[i] || r.URL.Path != "/windowsInventoryRelay" { t.Error("wrong assignment") }
                var items []model.InventoryItem
                if err := json.NewDecoder(r.Body).Decode(&items); err != nil { t.Error(err); return }
                if items == nil {
                    calls = append(calls, urls[i])
                    if tc.failConfig == i { http.Error(w,"no configuration",422); return }
                    site := config.SiteConfig{BaseURL:urls[i]}
                    site.ListPage.CardSelector, site.ListPage.StockSelector = ".vehicle-card", ".stock"
                    site.ListPage.TitleSelector, site.ListPage.URLSelector = "h2", "a"
                    site.DetailPage.Skip = true
                    json.NewEncoder(w).Encode(map[string]any{"url":urls[i],"dealershipId":"fixture","site":site})
                    return
                }
                if len(items) != 1 || items[0].StockID != []string{"STK-101","STK-202"}[i] { t.Errorf("wrong upload for %d: %+v",i,items) }
                uploads = append(uploads, urls[i])
                json.NewEncoder(w).Encode(map[string]any{"cachedItems":len(items),"upserted":tc.failImport != i})
            }))
            defer relay.Close()
            a.Origin = relay.URL
            ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
            defer cancel()
            var progress []string
            err = a.pullWithFetcher(ctx, func(text string) {
                progress = append(progress,text)
                if tc.name == "stop on second" && strings.HasPrefix(text,"Page 2 of 2: Checking") { cancel() }
            }, fixturePages{})
            if tc.name == "stop on second" {
                if err == nil || !strings.Contains(err.Error(),"Saved 1 vehicles") ||
                    !strings.Contains(err.Error(),"Pull stopped.\r\n"+urls[1]) || len(uploads) != 1 {
                    t.Fatalf("unexpected cancellation: %v, uploads %v",err,uploads)
                }
                return
            }
            if fmt.Sprint(calls) != fmt.Sprint(urls[:tc.count]) { t.Fatalf("config calls %v: %v",calls,err) }
            want := tc.count
            if tc.failConfig >= 0 { want-- }
            if len(uploads) != want { t.Fatalf("uploads %v, error %v, progress %v",uploads,err,progress) }
            failed := max(tc.failConfig,tc.failImport)
            if failed < 0 && err != nil { t.Fatal(err) }
            if failed >= 0 && (err == nil || !strings.Contains(err.Error(),"Failed.") || !strings.Contains(err.Error(),urls[failed])) { t.Fatalf("wrong failure: %v",err) }
            for _, text := range progress {
                for i, source := range urls {
                    if strings.Contains(text,fmt.Sprintf("Page %d of",i+1)) && !strings.Contains(text,source) { t.Errorf("wrong URL: %s",text) }
                }
            }
            for i, source := range urls[:tc.count] {
                if tc.failConfig != i && !strings.Contains(strings.Join(progress,"\n"),"Uploading 1 vehicles…\r\n"+source) { t.Errorf("missing upload status for %s",source) }
            }
            if failed >= 0 {
                line := strings.Split(err.Error(),"Failed.")[1]
                if !strings.Contains(strings.Split(line,"\r\nPage ")[0],urls[failed]) { t.Errorf("failure URL: %s",line) }
            }
        })
    }
}

type fixturePages struct{}
func (fixturePages) Fetch(_ context.Context, source string) (string,error) {
    page, err := url.Parse(source)
    if err != nil { return "", err }
    return fmt.Sprintf(`<html><body><div class="vehicle-card"><a href="/detail"><h2>2021 Honda Civic</h2></a><span class="stock">STK-%s</span></div></body></html>`,page.Query().Get("page")),nil
}
func (f fixturePages) FetchWithCookie(ctx context.Context, source, cookie string) (string,error) {
    return f.Fetch(ctx,source)
}
