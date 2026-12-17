package scrape

import (
	"bytes"
	"time"

	"go.uber.org/zap"
)

// subprocessProgress logs only fixed stage markers. The regular stderr
// capture still holds the detailed diagnostics for the final result.
type subprocessProgress struct {
	logger   *zap.Logger
	started  time.Time
	line     [96]byte
	length   int
	overflow bool
}

func (p *subprocessProgress) Write(data []byte) (int, error) {
	written := len(data)
	for len(data) > 0 {
		part, rest, newline := bytes.Cut(data, []byte("\n"))
		if len(part) > len(p.line)-p.length {
			p.overflow = true
		}
		if !p.overflow {
			p.length += copy(p.line[p.length:], part)
		}
		if newline {
			if !p.overflow {
				p.logStage(string(p.line[:p.length]))
			}
			p.length = 0
			p.overflow = false
		}
		data = rest
	}
	return written, nil
}

func (p *subprocessProgress) logStage(line string) {
	const prefix = "SCRAPE_PROGRESS "
	switch line {
	case prefix + "http_request", prefix + "browser_check", prefix + "browser_connect",
		prefix + "browser_navigation", prefix + "browser_challenge_check",
		prefix + "browser_content_stabilization", prefix + "browser_scroll",
		prefix + "camoufox_launch", prefix + "camoufox_slot_acquired",
		prefix + "camoufox_init_fingerprint", prefix + "camoufox_generate_fingerprint",
		prefix + "camoufox_create_manager", prefix + "camoufox_start_browser",
		prefix + "camoufox_open_tab", prefix + "camoufox_tab_ready", prefix + "camoufox_warmup",
		prefix + "camoufox_navigation", prefix + "camoufox_challenge_check",
		prefix + "camoufox_card_load", prefix + "detail_http_requests",
		prefix + "detail_browser_requests", prefix + "detail_camoufox_requests":
		p.logger.Info("Python fetch progress", zap.String("stage", line[len(prefix):]),
			zap.Duration("elapsed", time.Since(p.started)))
	}
}
