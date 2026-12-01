package scrape

import (
	"context"
	"os"
	"testing"
	"time"
)

// Opt-in: one normal website lookup, no anti-bot workaround and no API substitute.
func TestNHTSALive(t *testing.T) {
	vin := os.Getenv("NHTSA_LIVE_VIN")
	if vin == "" {
		t.Skip("set NHTSA_LIVE_VIN for one live website lookup")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pdf, failure := (&PlaywrightBrowser{}).NHTSALookup(ctx, vin, time.Now().UTC())
	if failure != nil {
		t.Fatalf("%s: %s", failure.Code, failure.Message)
	}
	if err := os.WriteFile("/tmp/nhtsa-live.pdf", pdf, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("VIN %s: generated %d PDF bytes", vin, len(pdf))
}
