package api

import (
    "net/http"
    "errors"
    "strings"
    "time"

    "github.com/google/uuid"
    "github.com/drewlesueur/tts-inventory-getter/internal/model"
    "github.com/drewlesueur/tts-inventory-getter/internal/store"
)

// Called only by TapToSign after it checks the signed download and current
// dealership settings. Never accept a desktop-selected target or service key.
func (s *Server) windowsInventory(w http.ResponseWriter, r *http.Request) {
    var req ScrapeSyncRequest
    err := decodeJSON(r, &req)
    var limit *http.MaxBytesError
    if errors.As(err, &limit) {
        http.Error(w, "Inventory exceeds the configured upload limit", 413)
        return
    }
    if err != nil || !validURL(req.URL) || req.DealershipID == "" || req.AccountID == "" {
        http.Error(w, "Invalid assignment", 400)
        return
    }
    if req.Items == nil {
        site, err := s.resolveSiteConfig(r.Context(), ScrapeOnceRequest{SourceURL:req.URL, DealershipID:req.DealershipID})
        if err != nil {
            http.Error(w, "No site configuration for this URL", 422)
            return
        }
        // The saved URL may differ from the template's sample query.
        site.BaseURL = req.URL
        writeJSON(w, 200, map[string]any{"url":req.URL, "dealershipId":req.DealershipID, "site":site})
        return
    }
    if len(req.Items) == 0 {
        http.Error(w, "Empty upload", 422)
        return
    }
    for i := range req.Items {
        item := &req.Items[i]
        if strings.TrimSpace(item.StockID) == "" { item.StockID = strings.TrimSpace(item.Stock) }
        if item.StockID == "" {
            http.Error(w, "Missing stock number", 422)
            return
        }
    }
    cached := store.CachedInventory{
        SourceURL:store.WindowsInventoryKey(req.DealershipID, req.URL), DealershipID:req.DealershipID,
        AccountID:req.AccountID, Items:req.Items, UpdatedAt:time.Now().UTC(),
    }
    if err := s.store.UpsertCachedInventory(r.Context(), cached); err != nil {
        http.Error(w, "Could not save inventory", 500)
        return
    }
    writeJSON(w, 200, map[string]int{"cachedItems":len(req.Items)})
}

// Check the scoped local upload before reusing an older scrape-once result.
// Keep the usual result ID and polling contract without changing the shared
// protected-host list or authorizing a verified reconciliation.
func (s *Server) serveWindowsInventory(w http.ResponseWriter, r *http.Request, req ScrapeOnceRequest) bool {
    cached, ok := store.WindowsInventory(r.Context(), s.store, req.DealershipID, req.SourceURL, scrapeOnceCacheTTL)
    if !ok { return false }
    id := uuid.NewString()
    result := resultFromCache(id, req.DealershipID, req.SourceURL, "windows|"+id, cached)
    if err := s.store.UpsertResult(r.Context(), result); err != nil {
        writeJSON(w, 500, model.ErrorResponse("STORE_ERROR", "Could not record desktop inventory"))
        return true
    }
    activity := result
    activity.Status = "cached"
    activity.FailureReason = "Synced inventory uploaded at "+cached.UpdatedAt.Format(time.RFC3339)
    s.reportScrapeActivity(activity, scrapeActivityTrigger(req.Options))
    writeJSON(w, 200, resultResponse(result))
    return true
}
