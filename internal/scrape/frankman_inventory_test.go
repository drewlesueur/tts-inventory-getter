package scrape

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFrankmanValidatesExcludedVehicles(t *testing.T) {
	now := time.Now()
	feed := `{"count":2,"generated":"` + now.Format(time.RFC3339) + `","vehicles":[
		{"stock":"A-1","vin":"4S4GUHD68T3726848","url":"https://frankmanmotors.com/listing/4s4guhd68t3726848/","fmc_certified":true},
		{"stock":"a1","vin":"1FTFW1ED0PFA90726","url":"https://frankmanmotors.com/listing/1ftfw1ed0pfa90726/","fmc_certified":false}]}`
	for _, certified := range []bool{true, false} {
		items, _, err := decodeFrankmanInventory([]byte(feed), "dealer", certified, now)
		if len(items) != 0 || err == nil || !strings.Contains(err.Error(), "duplicate vehicle identity") {
			t.Fatalf("certified=%t: invalid unselected row reached output: %v", certified, err)
		}
	}
}

func TestFrankmanCertificationStrictOnlyForFilteredScope(t *testing.T) {
	now := time.Now()
	for _, flag := range []string{`"true"`, `null`, `0`, `{}`, `[]`, ""} {
		metadata := ""
		if flag != "" {
			metadata = `,"fmc_certified":` + flag
		}
		feed := []byte(`{"count":1,"generated":"` + now.Format(time.RFC3339) + `","vehicles":[
			{"stock":"A-1","vin":"4S4GUHD68T3726848","url":"https://frankmanmotors.com/listing/4s4guhd68t3726848/"` + metadata + `}]}`)
		if items, _, err := decodeFrankmanInventory(feed, "dealer", true, now); len(items) != 0 || err == nil || !strings.Contains(err.Error(), "FMC Certified status") {
			t.Fatalf("certified accepted %q: %v", flag, err)
		}
		if items, _, err := decodeFrankmanInventory(feed, "dealer", false, now); len(items) != 1 || err != nil {
			t.Fatalf("unfiltered rejected %q: %v", flag, err)
		}
	}
}

func TestFrankmanFeedExpiresAtFortyEightHours(t *testing.T) {
	generated := time.Date(2026, time.November, 26, 2, 0, 0, 0, time.UTC)
	deadline := generated.Add(48 * time.Hour)
	feed := []byte(`{"count":0,"generated":"` + generated.Format(time.RFC3339) + `","vehicles":[]}`)
	if _, validUntil, err := decodeFrankmanInventory(feed, "dealer", false, deadline.Add(-time.Nanosecond)); err != nil || !validUntil.Equal(deadline) {
		t.Fatalf("valid feed immediately before deadline: valid until %v, error %v", validUntil, err)
	}
	if _, _, err := decodeFrankmanInventory(feed, "dealer", false, deadline); err == nil {
		t.Fatal("feed accepted at its expiry deadline")
	}
}

func BenchmarkFrankmanFeedDecode(b *testing.B) {
	path := os.Getenv("FRANKMAN_TEST_SNAPSHOT")
	if path == "" {
		b.Skip("set FRANKMAN_TEST_SNAPSHOT to a captured Frankman feed")
	}
	body, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	var feed struct {
		Generated time.Time `json:"generated"`
	}
	if err := json.Unmarshal(body, &feed); err != nil || feed.Generated.IsZero() {
		b.Fatalf("invalid snapshot generation timestamp: %v", err)
	}
	for _, scope := range []struct {
		name      string
		certified bool
	}{{"certified", true}, {"unfiltered", false}} {
		b.Run(scope.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				if items, _, err := decodeFrankmanInventory(body, "dealer", scope.certified, feed.Generated); err != nil || len(items) == 0 {
					b.Fatalf("decode failed: %v", err)
				}
			}
		})
	}
}
