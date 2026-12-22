package scrape

import (
	"bytes"
	"context"
	"net/url"
	"sync"
	"time"

	"go.uber.org/zap"
)

type runLogKey struct{}

const waitInterval = 10 * time.Second

type runLog struct {
	timer            *time.Timer
	mu               sync.Mutex
	logger           *zap.Logger
	started, changed time.Time
	stage            string
	fields           []zap.Field
}

// WithRunLog reports synchronous requests while the HTTP response is pending.
// The last stage is repeated during long waits, even inside a blocking fetch.
func WithRunLog(ctx context.Context, logger *zap.Logger, id, source string) (context.Context, func()) {
	if logger == nil || !logger.Core().Enabled(zap.InfoLevel) {
		return ctx, func() {}
	}
	log := &runLog{logger: logger.With(zap.String("resultId", id), zap.String("source", DiagnosticURL(source))), started: time.Now()}
	stop := func() {
		log.mu.Lock()
		defer log.mu.Unlock()
		if log.timer != nil {
			log.timer.Stop()
		}
		log.logger = nil
	}
	return context.WithValue(ctx, runLogKey{}, log), stop
}

func (l *runLog) heartbeat() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logger == nil || time.Since(l.changed) < waitInterval {
		return
	}
	l.logger.With(l.fields...).Info("scrape waiting", zap.String("stage", l.stage),
		zap.Int64("stageMs", time.Since(l.changed).Milliseconds()), zap.Int64("elapsedMs", time.Since(l.started).Milliseconds()))
	l.timer.Reset(waitInterval)
}

func LogRunStep(ctx context.Context, stage string, fields ...zap.Field) {
	l, _ := ctx.Value(runLogKey{}).(*runLog)
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logger == nil {
		return
	}
	now := time.Now()
	l.logger.With(fields...).Info("scrape progress", zap.String("stage", stage), zap.Int64("elapsedMs", now.Sub(l.started).Milliseconds()))
	l.stage, l.changed, l.fields = stage, now, fields
	if l.timer == nil {
		l.timer = time.AfterFunc(waitInterval, l.heartbeat)
	} else {
		l.timer.Reset(waitInterval)
	}
}

// Only expose numeric pagination, never query strings or browser credentials.
func listingPage(raw string) zap.Field {
	page := 1
	if u, err := url.Parse(raw); err == nil {
		if n := parsePositiveInt(u.Query().Get("page")); n > 0 {
			page = n
		}
	}
	return zap.Int("page", page)
}

// Python stderr can contain credentials. Forward only known progress markers,
// including when a line is split across writes. Ignore oversized lines.
type fetchProgressWriter struct {
	ctx  context.Context
	page zap.Field
	line []byte
}

func (w *fetchProgressWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		part, rest, end := bytes.Cut(p, []byte("\n"))
		if len(w.line) < 128 {
			w.line = append(w.line, part[:min(len(part), 128-len(w.line))]...)
		}
		if end {
			if stage, ok := bytes.CutPrefix(w.line, []byte("SCRAPE_STEP ")); ok {
				name := string(bytes.TrimSuffix(stage, []byte("\r")))
				switch name {
				case "curl_cffi", "brave_check", "brave_connect", "brave_navigate", "brave_render", "camoufox_check", "camoufox_launch", "camoufox_warmup", "camoufox_navigate", "camoufox_wait", "camoufox_scroll":
					LogRunStep(w.ctx, name, w.page)
				}
			}
			w.line = w.line[:0]
		}
		p = rest
	}
	return n, nil
}
