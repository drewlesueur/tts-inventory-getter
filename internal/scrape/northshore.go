package scrape

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

var northshoreTotal = regexp.MustCompile(`(?i)^([0-9][0-9,]*)\s+(?:used\s+|new\s+)?vehicles?\s+for sale\b`)

// Northshore's paginated results render in Chromium. Keep the Python launchers
// out of this run so a Firefox driver crash cannot block the fallback.
func (s Service) northshoreService() Service {
	if fetcher, ok := s.Fetcher.(*CurlFetcher); ok {
		s.Fetcher = fetcher.Fallback
		if s.Fetcher == nil {
			s.Fetcher = NewHTTPFetcher()
		}
	}
	browser := s.NorthshoreBrowser
	if browser == nil {
		browser = s.AltBrowser
	}
	if browser == nil {
		browser = s.Browser
	}
	s.Browser = browser
	s.AltBrowser = nil
	s.BatchDetailFetcher = nil
	if detail, ok := s.DetailFetcher.(HTMLDetailFetcher); ok {
		detail.Fetcher = s.Fetcher
		detail.Browser = browser
		s.DetailFetcher = detail
	}
	return s
}

func northshoreListingPrice(card *goquery.Selection, askingPrice string) string {
	// The site renders availability in the price block without an Asking Price label.
	for _, heading := range card.Find(".price-item.active h4").EachIter() {
		switch strings.ToLower(clean(heading.Text())) {
		case "sold":
			return "Sold"
		case "sale pending":
			return "Sale Pending"
		}
	}
	return extractBestPriceText(askingPrice)
}

// Northshore's next-page links move to /inventory.aspx. Keep the Chattanooga
// location on every request because that path also serves the Nashville lot.
func northshoreNextPage(pageURL string, doc *goquery.Document, selector string) []string {
	current := northshorePageNumber(pageURL)
	for _, link := range doc.Find(selector).EachIter() {
		next := absolutize(pageURL, link.AttrOr("href", ""))
		u, err := url.Parse(next)
		if err == nil && sameHost(pageURL, next) && u.Path == "/inventory.aspx" &&
			u.Query().Get("_location") == "14346" && northshorePageNumber(next) == current+1 {
			return []string{next}
		}
	}
	return nil
}

func northshorePageNumber(rawURL string) int {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	if n := parsePositiveInt(u.Query().Get("_page")); n > 0 {
		return n
	}
	return 1
}

func validateNorthshorePage(pageURL, html string) error {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return err
	}
	want := northshorePageNumber(pageURL)
	got := parsePositiveInt(strings.TrimSpace(doc.Find(".pagination-control li.active").First().Text()))
	if got != want {
		return fmt.Errorf("Northshore requested page %d but response reported page %d", want, got)
	}
	return nil
}
