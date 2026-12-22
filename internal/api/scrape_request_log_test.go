package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestScrapeRunLogsRejectedRequests(t *testing.T) {
	for _, tc := range []struct {
		method, key string
		status      int
	}{
		{"POST", "secret-bad-key", http.StatusUnauthorized},
		{"GET", "secret-key", http.StatusMethodNotAllowed},
		{"POST", "secret-key", http.StatusBadRequest},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			s := &Server{logger: zap.New(core), cfg: config.Config{ServiceKey: "secret-key", RateLimitBurst: 10, RateLimitRPS: 10, RequestBodyLimitMB: 1}}
			r := httptest.NewRequest(tc.method, "/v1/scrape/run?token=secret-query", strings.NewReader("secret-body"))
			r.Header.Set("X-Service-Key", tc.key)
			w := httptest.NewRecorder()
			s.Router().ServeHTTP(w, r)
			entries := logs.All()
			if w.Code != tc.status || len(entries) < 2 {
				t.Fatalf("status %d, logs %v", w.Code, entries)
			}
			first, last := entries[0].ContextMap(), entries[len(entries)-1].ContextMap()
			if first["stage"] != "request_received" || last["stage"] != "request_failed" || last["httpStatus"] != int64(tc.status) || first["resultId"] == nil || first["resultId"] != last["resultId"] {
				t.Fatalf("unexpected stages: %v", entries)
			}
			for _, entry := range entries {
				if strings.Contains(fmt.Sprint(entry.ContextMap()), "secret") {
					t.Fatal("leaked request data")
				}
			}
		})
	}
}
