package api

import (
    "bytes"
    "context"
    "fmt"
    "io"
    "net/http"
    "os"
    "os/exec"
    "path/filepath"
    "strconv"
    "time"

    "go.uber.org/zap"
)

var windowsBuildSlot = make(chan struct{}, 1)

// Only the fixed client package is compiled. No request data or dealership
// credentials enter the build. TapToSign personalizes the response separately.
func (s *Server) windowsDownload(w http.ResponseWriter, r *http.Request) {
    if s.cfg.ServiceKey == "" || s.cfg.ServiceKey == "replace-with-strong-key" {
        http.Error(w, "Private service key required", http.StatusForbidden)
        return
    }
    path := os.Getenv("WINDOWS_GETTER_TEMPLATE")
    if path == "" {
        dir, err := os.MkdirTemp("", "inventory-windows-*")
        if err != nil {
            http.Error(w, "Build storage unavailable", http.StatusInternalServerError)
            return
        }
        defer os.RemoveAll(dir)
        path = filepath.Join(dir, "tts_inventory_getter.exe")
        if err := buildWindowsGetter(r.Context(), path); err != nil {
            s.logger.Error("Windows Inventory Getter build failed", zap.Error(err))
            http.Error(w, "Windows build unavailable", http.StatusServiceUnavailable)
            return
        }
    }
    file, err := os.Open(path)
    if err != nil {
        http.Error(w, "Windows template unavailable", http.StatusServiceUnavailable)
        return
    }
    defer file.Close()
    info, err := file.Stat()
    if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
        http.Error(w, "Invalid Windows template", http.StatusInternalServerError)
        return
    }
    w.Header().Set("Cache-Control", "no-store")
    if supportsSecondPage(file, info.Size()) {
        w.Header().Set("X-TTS-Windows-Pages", "2")
    }
    w.Header().Set("Content-Type", "application/octet-stream")
    w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
    io.Copy(w, file)
}

// A prebuilt template or on-demand checkout can lag behind this server.
// encoding/json needs the assignment field tag in the executable's type
// metadata even in stripped builds. Check the same file we will stream,
// without advancing its offset or buffering a whole EXE per request.
func supportsSecondPage(file io.ReaderAt, size int64) bool {
    tag := []byte(`json:"secondaryToken,omitempty"`)
    buf := make([]byte, 64<<10)
    for offset := int64(0); offset < size; offset += int64(len(buf)-len(tag)+1) {
        n, err := file.ReadAt(buf, offset)
        if bytes.Contains(buf[:n], tag) { return true }
        if err != nil { break }
    }
    return false
}

func buildWindowsGetter(parent context.Context, path string) error {
    ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
    defer cancel()
    select {
    case windowsBuildSlot <- struct{}{}:
        defer func() { <-windowsBuildSlot }()
    case <-ctx.Done():
        return ctx.Err()
    }
    cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-buildvcs=false", "-trimpath",
        "-ldflags=-s -w -H=windowsgui", "-o", path, "./cmd/url-inventory-getter")
    cmd.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0", "GOTOOLCHAIN=local",
        "GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOFLAGS=")
    if output, err := cmd.CombinedOutput(); err != nil {
        return fmt.Errorf("go build: %w: %.2048s", err, output)
    }
    return nil
}
