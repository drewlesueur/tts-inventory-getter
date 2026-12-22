package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestImageProxy(t *testing.T) {
	const jpeg = "\xff\xd8\xff\xe0jpeg bytes"
	const image = "00b15303ee005b0a8f929f2156d33e2cef/800x600/2014-volkswagen-jetta-s-4dr-sedan-6a.jpg"
	const requestURL = "https://" + imageHost + pathPrefix + "cdn05/" + image
	const upstreamURL = "https://cdn05.carsforsale.com/" + image

	for _, test := range []struct {
		name           string
		method         string
		url            string
		upstreamStatus int
		wantStatus     int
		wantImage      bool
	}{
		{"Clearfield", http.MethodGet, "https://" + clearfieldImageHost + pathPrefix + "cdn05/" + image, http.StatusOK, http.StatusOK, true},
		{"Clearfield API isolation", http.MethodGet, "https://" + clearfieldImageHost + "/v1/scrape/once", 0, http.StatusNotFound, false},
		{"get", http.MethodGet, requestURL, http.StatusOK, http.StatusOK, true},
		{"head", http.MethodHead, requestURL, http.StatusOK, http.StatusOK, false},
		{"missing image", http.MethodGet, requestURL, http.StatusNotFound, http.StatusNotFound, false},
		{"wrong host", http.MethodGet, "https://example.com" + pathPrefix + "cdn05/" + image, 0, http.StatusNotFound, false},
		{"invalid CDN", http.MethodGet, "https://" + imageHost + pathPrefix + "cdn05.example.com/" + image, 0, http.StatusNotFound, false},
		{"encoded slash in CDN", http.MethodGet, "https://" + imageHost + pathPrefix + "cdn05%2Fother/" + image, 0, http.StatusNotFound, false},
		{"overlong CDN", http.MethodGet, "https://" + imageHost + pathPrefix + "cdn" + strings.Repeat("1", 61) + "/" + image, 0, http.StatusNotFound, false},
		{"missing path", http.MethodGet, "https://" + imageHost + pathPrefix + "cdn05/", 0, http.StatusNotFound, false},
		{"wrong method", http.MethodPost, requestURL, 0, http.StatusMethodNotAllowed, false},
		{"missing HomeNet path", http.MethodGet, "https://" + imageHost + homeNetPathPrefix, 0, http.StatusNotFound, false},
		{"wrong HomeNet host", http.MethodGet, "https://example.com" + homeNetPathPrefix + image, 0, http.StatusNotFound, false},
		{"wrong HomeNet method", http.MethodPost, "https://" + imageHost + homeNetPathPrefix + image, 0, http.StatusMethodNotAllowed, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if test.upstreamStatus == 0 {
					t.Fatal("unexpected CDN request")
				}
				if r.URL.String() != upstreamURL || r.Method != test.method {
					t.Fatalf("upstream request = %s %s, want %s %s", r.Method, r.URL, test.method, upstreamURL)
				}
				return &http.Response{
					StatusCode: test.upstreamStatus,
					Header:     http.Header{"Content-Type": {"image/jpeg"}},
					Body:       io.NopCloser(strings.NewReader(jpeg)),
				}, nil
			})
			response := httptest.NewRecorder()
			imageHandler(transport).ServeHTTP(response, httptest.NewRequest(test.method, test.url, nil))
			if test.upstreamStatus != 0 && calls != 1 {
				t.Errorf("made %d upstream requests, want 1", calls)
			}
			if response.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", response.Code, test.wantStatus)
			}
			if test.wantStatus == http.StatusOK && response.Header().Get("Content-Type") != "image/jpeg" {
				t.Errorf("content type = %q, want image/jpeg", response.Header().Get("Content-Type"))
			}
			if test.wantImage && response.Body.String() != jpeg {
				t.Errorf("body = %q, want %q", response.Body.String(), jpeg)
			}
			if test.method == http.MethodHead && response.Body.Len() != 0 {
				t.Errorf("HEAD returned a body")
			}
		})
	}
}

func TestImageProxyRejectsSVGOverHTTPS(t *testing.T) {
	const svg = `<svg xmlns="http://www.w3.org/2000/svg"/>`
	for _, mediaType := range []string{"image/svg+xml", "image/jpeg", "image/avif"} {
		t.Run(mediaType, func(t *testing.T) {
			server := httptest.NewTLSServer(imageHandler(roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {mediaType}},
					Body:       io.NopCloser(strings.NewReader(svg)),
				}, nil
			})))
			defer server.Close()
			request, err := http.NewRequest(http.MethodGet, server.URL+pathPrefix+"cdn05/example.jpg", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Host = imageHost
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusBadGateway || strings.Contains(string(body), svg) {
				t.Fatalf("status = %d, body = %q", response.StatusCode, body)
			}
		})
	}
}

func TestRasterSignatures(t *testing.T) {
	for _, test := range []struct{ mediaType, prefix string }{
		{"image/png", "\x89PNG\r\n\x1a\n"},
		{"image/gif", "GIF89a"},
		{"image/webp", "RIFF\x00\x00\x00\x00WEBPVP8 "},
		{"image/avif", "\x00\x00\x00\x14ftypavif\x00\x00\x00\x00mif1"},
		{"image/avif", "\x00\x00\x00\x14ftypmif1\x00\x00\x00\x00avif"},
	} {
		if !matchesRasterType([]byte(test.prefix), test.mediaType) {
			t.Errorf("rejected %s signature %q", test.mediaType, test.prefix)
		}
	}
}

func TestImageProxyForwardsPathAndValidators(t *testing.T) {
	const forwarded = "/stock//800x600/photo%20one%2fside.jpg?size=large&tag=a%2Bb"
	request := httptest.NewRequest(http.MethodGet, "https://"+strings.ToUpper(imageHost)+":443"+pathPrefix+"cdn%30%36"+forwarded, nil)
	request.Header.Set("If-None-Match", `"photo"`)
	response := httptest.NewRecorder()
	imageHandler(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "cdn06.carsforsale.com" || r.URL.RequestURI() != forwarded {
			t.Fatalf("unexpected upstream URL %s", r.URL)
		}
		if tag := r.Header.Get("If-None-Match"); tag != `"photo"` {
			t.Fatalf("upstream If-None-Match = %q", tag)
		}
		return &http.Response{
			StatusCode: http.StatusNotModified,
			Header:     http.Header{"Etag": {`"photo"`}},
			Body:       http.NoBody,
		}, nil
	})).ServeHTTP(response, request)
	if response.Code != http.StatusNotModified || response.Body.Len() != 0 || response.Header().Get("ETag") != `"photo"` {
		t.Fatalf("response = %d, headers %v, body %q", response.Code, response.Header(), response.Body)
	}
}

func TestHomeNetImageProxyForwardsToFixedHost(t *testing.T) {
	const pathAndQuery = "/other.example/0x0/photo%20one%2fside.jpg?size=large&tag=a%2Bb"
	const jpeg = "\xff\xd8\xff\xe0jpeg bytes"
	for _, tc := range []struct{ host, method string }{
		{imageHost, http.MethodGet}, {imageHost, http.MethodHead},
		{clearfieldImageHost, http.MethodGet}, {clearfieldImageHost, http.MethodHead},
	} {
		t.Run(tc.host+"/"+tc.method, func(t *testing.T) {
			method := tc.method
			request := httptest.NewRequest(method, "https://"+tc.host+"/homenet-images"+pathAndQuery, nil)
			response := httptest.NewRecorder()
			imageHandler(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != method || r.URL.String() != "https://content.homenetiol.com"+pathAndQuery {
					t.Fatalf("unexpected upstream request %s %s", r.Method, r.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"image/jpeg"}},
					Body:       io.NopCloser(strings.NewReader(jpeg)),
				}, nil
			})).ServeHTTP(response, request)
			wantBody := jpeg
			if method == http.MethodHead {
				wantBody = ""
			}
			if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/jpeg" || response.Body.String() != wantBody {
				t.Fatalf("response = %d, headers %v, body %q", response.Code, response.Header(), response.Body)
			}
		})
	}
}

func TestImageProxyUpstreamErrors(t *testing.T) {
	for _, test := range []struct {
		name           string
		upstreamStatus int
		header         http.Header
		err            error
		wantStatus     int
	}{
		{"external redirect", http.StatusFound, http.Header{"Location": {"https://example.com/photo.jpg"}}, nil, http.StatusBadGateway},
		{"CDN redirect", http.StatusTemporaryRedirect, http.Header{"Location": {"https://cdn06.carsforsale.com/photo.jpg"}}, nil, http.StatusBadGateway},
		{"unsolicited 304", http.StatusNotModified, nil, nil, http.StatusBadGateway},
		{"upstream failure", http.StatusServiceUnavailable, nil, nil, http.StatusBadGateway},
		{"non-image", http.StatusOK, http.Header{"Content-Type": {"text/html"}}, nil, http.StatusBadGateway},
		{"SVG", http.StatusOK, http.Header{"Content-Type": {"image/svg+xml"}}, nil, http.StatusBadGateway},
		{"SVG with charset", http.StatusOK, http.Header{"Content-Type": {"Image/SVG+XML; charset=utf-8"}}, nil, http.StatusBadGateway},
		{"network failure", 0, nil, errors.New("connection failed"), http.StatusBadGateway},
		{"timeout", 0, nil, context.DeadlineExceeded, http.StatusGatewayTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if calls != 1 {
					t.Fatal("proxy followed upstream redirect")
				}
				if test.err != nil {
					return nil, test.err
				}
				return &http.Response{
					StatusCode: test.upstreamStatus,
					Header:     test.header,
					Body:       io.NopCloser(strings.NewReader("upstream error body")),
				}, nil
			})
			request := httptest.NewRequest(http.MethodGet, "https://"+imageHost+pathPrefix+"cdn05/photo.jpg", nil)
			response := httptest.NewRecorder()
			imageHandler(transport).ServeHTTP(response, request)
			if calls != 1 || response.Code != test.wantStatus {
				t.Fatalf("upstream calls = %d, status = %d, want 1 call and status %d", calls, response.Code, test.wantStatus)
			}
			if response.Header().Get("Location") != "" || strings.Contains(response.Body.String(), "upstream error body") {
				t.Fatalf("returned an upstream redirect or error body: headers %v, body %q", response.Header(), response.Body)
			}
		})
	}
}
