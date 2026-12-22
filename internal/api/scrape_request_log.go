package api

import (
	"context"
	"net/http"

	"github.com/drewlesueur/tts-inventory-getter/internal/scrape"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type scrapeRequestID struct{}

type scrapeResponse struct {
	http.ResponseWriter
	status int
}

func (w *scrapeResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *scrapeResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Start before rate limiting, authentication and body reads. A rejected
// request never reaches the scraper, so it has no stored scrape diagnostics.
func (s *Server) logScrapeRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/scrape/run" {
			next.ServeHTTP(w, r)
			return
		}
		id := uuid.NewString()
		ctx, stop := scrape.WithRunLog(context.WithValue(r.Context(), scrapeRequestID{}, id), s.logger, id)
		defer stop()
		scrape.LogRunStep(ctx, "request_received", zap.String("method", r.Method), zap.String("path", r.URL.Path))
		response := &scrapeResponse{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(response, r.WithContext(ctx))
		if response.status >= 400 {
			scrape.LogRunStep(ctx, "request_failed", zap.Int("httpStatus", response.status), zap.String("reason", http.StatusText(response.status)))
		}
	})
}
