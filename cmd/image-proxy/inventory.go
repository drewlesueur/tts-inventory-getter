package main

import (
    "net"
    "net/http"
    "net/http/httputil"
    "net/url"
    "strings"
    "time"
)

const inventoryHost = "inventory.demoesign.com"

// The image and inventory hosts share one public listener and autocert cache. Only the
// inventory host can reach the local Getter API. Keep metrics local.
func publicHandler(images http.Handler) http.Handler {
    upstream := &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
    inventory := &httputil.ReverseProxy{
        Rewrite: func(p *httputil.ProxyRequest) {
            p.SetURL(upstream)
            p.SetXForwarded()
        },
    }
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        host := r.Host
        if name, _, err := net.SplitHostPort(host); err == nil { host = name }
        if !strings.EqualFold(host, inventoryHost) {
            images.ServeHTTP(w, r)
            return
        }
        if r.URL.Path != "/healthz" && !strings.HasPrefix(r.URL.Path, "/v1/") {
            http.NotFound(w, r)
            return
        }
        if r.URL.Path != "/healthz" {
            key := r.Header.Get("X-Service-Key")
            if key == "" || key == "replace-with-strong-key" {
                http.Error(w, "Private service key required", http.StatusUnauthorized)
                return
            }
        }
        // A scrape or cold Windows build can exceed the image write timeout.
        _ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(15*time.Minute))
        inventory.ServeHTTP(w, r)
    })
}
