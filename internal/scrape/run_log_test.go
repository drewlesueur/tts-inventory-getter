package scrape

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestRunLogFetcherProgress(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	const source = "https://user:password@example.test/inventory/new?page=8&token=secret"
	ctx, stop := WithRunLog(context.Background(), zap.New(core), "run-1", source)
	defer stop()
	writer := fetchProgressWriter{ctx: ctx, page: listingPage(source)}
	for _, part := range []string{
		"Cookie: secret\nSCRAPE_STEP secret\n",
		strings.Repeat("x", 4096) + "SCRAPE_STEP brave_check\nSCRAPE_ST",
		"EP camoufox_navigate\r\n",
	} {
		if n, err := writer.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("short write: %d, %v", n, err)
		}
	}
	// The stage must already be visible before the subprocess exits.
	if logs.Len() != 1 {
		t.Fatalf("unexpected live logs: %v", logs.All())
	}
	log := ctx.Value(runLogKey{}).(*runLog)
	log.heartbeat()
	log.mu.Lock()
	log.changed = log.changed.Add(-waitInterval)
	log.mu.Unlock()
	log.heartbeat()
	stop()
	log.heartbeat()
	entries := logs.All()
	if len(entries) != 2 || entries[1].Message != "scrape waiting" {
		t.Fatalf("missing heartbeat: %v", entries)
	}
	for _, entry := range entries {
		fields := entry.ContextMap()
		if fields["stage"] != "camoufox_navigate" || fields["page"] != int64(8) ||
			fields["resultId"] != "run-1" || fields["source"] != "https://example.test/inventory/new" {
			t.Fatalf("unexpected log fields: %v", fields)
		}
	}
}
