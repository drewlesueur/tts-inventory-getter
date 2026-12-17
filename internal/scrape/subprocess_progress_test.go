package scrape

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestSubprocessProgressLogsOnlyCompleteKnownStages(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	progress := &subprocessProgress{logger: zap.New(core), started: time.Now()}
	progress.Write([]byte("SCRAPE_PROGRESS browser_"))
	if logs.Len() != 0 {
		t.Fatal("logged a stage before the line ended")
	}

	for _, chunk := range []string{
		"navigation\nordinary stderr\nSCRAPE_PROGRESS unexpected\n",
		"SCRAPE_PROGRESS http_request " + strings.Repeat("x", 200),
		"SCRAPE_PROGRESS http_request\nSCRAPE_PROGRESS camoufox_launch\n",
	} {
		n, err := progress.Write([]byte(chunk))
		if n != len(chunk) || err != nil {
			t.Fatalf("Write accepted %d of %d bytes with error %v", n, len(chunk), err)
		}
	}

	var stages []string
	for _, entry := range logs.All() {
		stages = append(stages, entry.ContextMap()["stage"].(string))
	}
	want := []string{"browser_navigation", "camoufox_launch"}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("logged stages %v, want %v", stages, want)
	}
}
