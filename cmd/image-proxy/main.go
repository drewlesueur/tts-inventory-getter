package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/acme/autocert"
)

const (
	imageHost           = "images.incredibleautosalesbountiful.com"
	clearfieldImageHost = "images.incredibleautosalesclearfield.com"
	pathPrefix          = "/carsforsale-images/"
	homeNetPathPrefix   = "/homenet-images/"
	homeNetImageHost    = "content.homenetiol.com"
)

var cdnName = regexp.MustCompile(`^cdn[0-9]{1,60}$`)

func main() {
	addr := flag.String("listen", ":443", "HTTPS listen address")
	cert := flag.String("tls-cert", "", "PEM certificate chain for "+imageHost+", "+clearfieldImageHost+" and "+inventoryHost)
	key := flag.String("tls-key", "", "PEM private key for the certificate")
	cacheDir := flag.String("cert-cache", "data/image-proxy-certs", "persistent directory for automatic TLS certificates")
	challengeAddr := flag.String("acme-http-listen", ":80", "HTTP-01 challenge listen address, empty to use only TLS-ALPN-01")
	flag.Parse()
	if (*cert == "") != (*key == "") {
		log.Fatal("supply both -tls-cert and -tls-key to use a certificate file")
	}

	server := &http.Server{
		Addr:              *addr,
		Handler:           publicHandler(imageHandler(nil)),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       time.Minute,
	}
	if *cert == "" {
		if err := prepareCertCache(*cacheDir); err != nil {
			log.Fatalf("prepare certificate cache %q: %v", *cacheDir, err)
		}
		manager := &autocert.Manager{
			Cache:      autocert.DirCache(*cacheDir),
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(imageHost, clearfieldImageHost, inventoryHost),
		}
		server.TLSConfig = manager.TLSConfig()
		if *challengeAddr != "" {
			challengeServer := &http.Server{
				Addr:              *challengeAddr,
				Handler:           manager.HTTPHandler(http.NotFoundHandler()),
				ReadHeaderTimeout: 5 * time.Second,
				WriteTimeout:      10 * time.Second,
				IdleTimeout:       time.Minute,
			}
			listener, err := net.Listen("tcp", challengeServer.Addr)
			if err != nil {
				log.Fatalf("listen for ACME HTTP-01 challenges: %v", err)
			}
			go func() { log.Fatal(challengeServer.Serve(listener)) }()
		}
	}
	log.Fatal(server.ListenAndServeTLS(*cert, *key))
}

func prepareCertCache(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// Autocert can serve an issued certificate in memory even if writing its cache fails.
	probe, err := os.CreateTemp(dir, ".write-test-")
	if err != nil {
		return err
	}
	return errors.Join(probe.Close(), os.Remove(probe.Name()))
}

func imageHandler(transport http.RoundTripper) http.Handler {
	client := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		path := r.URL.EscapedPath()
		carsForSalePath, carsForSale := strings.CutPrefix(path, pathPrefix)
		imagePath, homeNet := strings.CutPrefix(path, homeNetPathPrefix)
		if (!strings.EqualFold(host, imageHost) && !strings.EqualFold(host, clearfieldImageHost)) || (!carsForSale && !homeNet) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		upstreamHost := homeNetImageHost
		if carsForSale {
			segment, remaining, _ := strings.Cut(carsForSalePath, "/")
			cdn, err := url.PathUnescape(segment)
			if err != nil || !cdnName.MatchString(cdn) {
				http.NotFound(w, r)
				return
			}
			upstreamHost = cdn + ".carsforsale.com"
			imagePath = remaining
		}
		if imagePath == "" {
			http.NotFound(w, r)
			return
		}
		escapedPath := "/" + imagePath
		decodedPath, _ := url.PathUnescape(escapedPath) // EscapedPath returns valid escapes.
		upstreamURL := url.URL{
			Scheme:     "https",
			Host:       upstreamHost,
			Path:       decodedPath,
			RawPath:    escapedPath,
			RawQuery:   r.URL.RawQuery,
			ForceQuery: r.URL.ForceQuery,
		}
		upstream, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL.String(), nil)
		if err != nil {
			http.Error(w, "Invalid image URL", http.StatusBadRequest)
			return
		}
		for _, name := range []string{"If-None-Match", "If-Modified-Since"} {
			upstream.Header[name] = r.Header.Values(name)
		}
		response, err := client.Do(upstream)
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "Image CDN timed out", http.StatusGatewayTimeout)
			return
		}
		if err != nil {
			http.Error(w, "Image CDN unavailable", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		var image io.Reader

		switch response.StatusCode {
		case http.StatusNotFound, http.StatusGone:
			http.NotFound(w, r)
			return
		case http.StatusOK:
			mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
			if err != nil {
				http.Error(w, "Unsupported CDN image type", http.StatusBadGateway)
				return
			}
			switch mediaType {
			case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif":
			default:
				http.Error(w, "Unsupported CDN image type", http.StatusBadGateway)
				return
			}
			if r.Method == http.MethodGet {
				body := bufio.NewReaderSize(response.Body, 512)
				prefix, err := body.Peek(512)
				if errors.Is(err, context.DeadlineExceeded) {
					http.Error(w, "Image CDN timed out", http.StatusGatewayTimeout)
					return
				}
				if (err != nil && err != io.EOF) || !matchesRasterType(prefix, mediaType) {
					http.Error(w, "Invalid CDN image", http.StatusBadGateway)
					return
				}
				image = body
			}
			w.Header().Set("Content-Type", mediaType)
		case http.StatusNotModified:
			if upstream.Header.Get("If-None-Match") == "" && upstream.Header.Get("If-Modified-Since") == "" {
				http.Error(w, "Unexpected CDN response", http.StatusBadGateway)
				return
			}
		default:
			http.Error(w, "Image CDN unavailable", http.StatusBadGateway)
			return
		}
		for _, name := range []string{"Content-Length", "Content-Encoding", "Cache-Control", "Age", "Date", "Etag", "Expires", "Last-Modified", "Vary"} {
			if values := response.Header.Values(name); len(values) > 0 {
				w.Header()[name] = values
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.WriteHeader(response.StatusCode)
		if image != nil {
			if _, err := io.Copy(w, image); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	})
}

func matchesRasterType(prefix []byte, mediaType string) bool {
	if mediaType != "image/avif" {
		return http.DetectContentType(prefix) == mediaType
	}
	// Go's content sniffer does not detect AVIF. Check the leading file type box.
	if len(prefix) < 16 || string(prefix[4:8]) != "ftyp" {
		return false
	}
	boxSize := binary.BigEndian.Uint32(prefix[:4])
	if boxSize < 16 || boxSize%4 != 0 {
		return false
	}
	if string(prefix[8:12]) == "avif" || string(prefix[8:12]) == "avis" {
		return true
	}
	for offset := 16; offset+4 <= min(len(prefix), int(boxSize)); offset += 4 {
		if brand := string(prefix[offset : offset+4]); brand == "avif" || brand == "avis" {
			return true
		}
	}
	return false
}
