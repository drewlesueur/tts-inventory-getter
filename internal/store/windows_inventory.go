package store

import (
    "context"
    "crypto/sha256"
    "fmt"
    "time"
    "strings"
)

// The existing cache has a single primary key and a host-wide fallback.
// Use a hostless namespace so an end-user upload cannot become another
// dealership's inventory, even when both dealerships use the same URL.
func WindowsInventoryKey(dealer, source string) string {
    source = strings.TrimSpace(source)
    if !strings.Contains(source, "://") { source = "https://"+source }
    return fmt.Sprintf("windows:%x", sha256.Sum256([]byte(dealer+"\x00"+NormalizeURLKey(source))))
}

func WindowsInventory(ctx context.Context, db ResultStore, dealer, source string, maxAge time.Duration) (CachedInventory, bool) {
    cached, err := db.GetCachedInventory(ctx, WindowsInventoryKey(dealer, source))
    if err != nil || cached.DealershipID != dealer || len(cached.Items) == 0 || time.Since(cached.UpdatedAt) >= maxAge {
        return CachedInventory{}, false
    }
    // A later hybrid sync replaces the same feed. Don't mask it with an
    // older desktop upload until the end of the scheduling interval.
    if shared, err := db.GetCachedInventory(ctx, source); err == nil && shared.UpdatedAt.After(cached.UpdatedAt) && len(shared.Items) > 0 && (shared.DealershipID == "" || shared.DealershipID == dealer) {
        return shared, true
    }
    cached.SourceURL = source
    return cached, true
}
