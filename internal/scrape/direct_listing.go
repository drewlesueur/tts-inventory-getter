package scrape

import (
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

const (
	ultimateHTTPTimeout = time.Minute
	choiceAutoSite      = "url::choiceautout.com/listing"
	mesaSite            = "url::www.cactusjacksauto.com/locations/mesa"
	ultimateSite        = "url::www.ultimatepowersportsaz.com/_root"
	atlantaSite         = "url::atlantausedcarsinc.com/inventory"
)

// These sites expose all data over HTTP. Use the existing safe HTTP client
// for this run, without launching a browser or waiting for the shared slot.
func (s Service) directListingService(name string) Service {
	switch name {
	case "cardomemi.com", "redrocknissan", config.CRSSite, mountainAutoSite, atlantaSite, mesaSite, choiceAutoSite, ultimateSite:
	default:
		return s
	}
	f := s.Fetcher
	if c, ok := f.(*CurlFetcher); ok {
		f = c.Fallback
	}
	httpFetcher, ok := f.(*HTTPFetcher)
	if !ok || httpFetcher.ProxyURL != "" {
		return s
	}
	if name == ultimateSite && httpFetcher.client.Timeout < ultimateHTTPTimeout {
		// The full inventory response exceeds 1 MB and can take over 25 seconds.
		copyFetcher := *httpFetcher
		client := *httpFetcher.client
		client.Timeout = ultimateHTTPTimeout
		copyFetcher.client = &client
		httpFetcher = &copyFetcher
	}
	s.Fetcher = struct{ Fetcher }{httpFetcher}
	s.Browser, s.AltBrowser = nil, nil
	if detail, ok := s.DetailFetcher.(HTMLDetailFetcher); ok {
		detail.Fetcher = s.Fetcher
		detail.Browser = nil
		s.DetailFetcher = detail
		s.BatchDetailFetcher = nil
	}
	return s
}
