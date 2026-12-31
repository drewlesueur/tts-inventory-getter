package scrape

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/chromedp/cdproto/dom"
    "github.com/chromedp/cdproto/network"
    "github.com/drewlesueur/tts-inventory-getter/internal/model"
	"github.com/chromedp/chromedp"
	"github.com/drewlesueur/tts-inventory-getter/internal/config"
)

type ChromeBrowser struct {
	ctx  context.Context
	opts []chromedp.ExecAllocatorOption
}

func chromeBrowserErrorf(format string, args ...any) {
	if format == "unhandled node event %T" && len(args) == 1 {
		if _, ok := args[0].(*dom.EventAdoptedStyleSheetsModified); ok {
			return
		}
	}
	log.Printf("ERROR: "+format, args...)
}

func NewChromeBrowser(headless bool) (*ChromeBrowser, context.CancelFunc) {
	return NewChromeBrowserWithPath(headless, detectChromeExecPath())
}

func NewChromeBrowserWithPath(headless bool, executable string) (*ChromeBrowser, context.CancelFunc) {
	opts := append([]chromedp.ExecAllocatorOption(nil), chromedp.DefaultExecAllocatorOptions[:]...)
	if executable != "" {
		opts = append(opts, chromedp.ExecPath(executable))
	}
	if headless {
		opts = append(opts, chromedp.Headless, chromedp.DisableGPU)
	}
	opts = append(opts,
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("disable-infobars", true),
		chromedp.Flag("excludeSwitches", "enable-automation"),
		chromedp.UserAgent("Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
		chromedp.WindowSize(1366, 768),
	)
	lifetime, cancel := context.WithCancel(context.Background())
	return &ChromeBrowser{ctx: lifetime, opts: opts}, cancel
}

func detectChromeExecPath() string {
	candidates := []string{
		strings.TrimSpace(os.Getenv("CHROME_BIN")),
		strings.TrimSpace(os.Getenv("CHROME_PATH")),
		"/usr/bin/google-chrome",
		"/usr/bin/chromium-browser",
		"/usr/bin/chromium",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
	}
	if runtime.GOOS == "windows" {
		for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LOCALAPPDATA")} {
			if root != "" {
				candidates = append(candidates, filepath.Join(root, "Google", "Chrome", "Application", "chrome.exe"),
					filepath.Join(root, "Microsoft", "Edge", "Application", "msedge.exe"))
			}
		}
	}

	for _, c := range candidates {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser", "brave-browser", "microsoft-edge"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func (b *ChromeBrowser) Render(ctx context.Context, urlStr string, site config.SiteConfig) (resultHTML string, resultErr error) {
    started:=time.Now()
    var finalURL string
    defer func(){recordPageDiagnostic(ctx,"fetch","chrome",urlStr,finalURL,resultHTML,0,started,resultErr)}()
	release, err := AcquireBrowserSlot(ctx)
	if err != nil {
		return "", err
	}
	var browserCmd *exec.Cmd
	opts := append([]chromedp.ExecAllocatorOption(nil), b.opts...)
	opts = append(opts, chromedp.ModifyCmdFunc(func(cmd *exec.Cmd) {
		manageChildProcess(cmd)
		browserCmd = cmd
	}))
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(b.ctx, opts...)
	tabCtx, cancelTab := chromedp.NewContext(allocCtx, chromedp.WithErrorf(chromeBrowserErrorf))
	defer func() {
		cancelTab()
		cancelAlloc()
		clean := cleanChildProcessGroup(browserCmd)
		release(clean)
		if !clean && resultErr == nil {
			resultHTML = ""
			resultErr = fmt.Errorf("could not verify Chrome process group cleanup")
		}
	}()
    chromedp.ListenTarget(tabCtx,func(event interface{}) {
        if response,ok:=event.(*network.EventResponseReceived);ok && response.Type==network.ResourceTypeDocument {
            RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"document_response",Method:"chrome",URL:response.Response.URL,HTTPStatus:int(response.Response.Status),Message:"Browser document response (main frame or subframe)"})
        }
        if failure,ok:=event.(*network.EventLoadingFailed);ok && failure.Type==network.ResourceTypeDocument {
            RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"network_error",Method:"chrome",URL:urlStr,Message:failure.ErrorText})
        }
    })
	timeoutCtx, cancel := context.WithTimeout(tabCtx, 45*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	// Phase 1: navigate and read final URL immediately to fail fast on bad redirects.
	if err := chromedp.Run(timeoutCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			return chromedp.Evaluate(`Object.defineProperty(navigator, 'webdriver', {get: () => undefined})`, nil).Do(ctx)
		}),
		chromedp.Navigate(urlStr),
		chromedp.Sleep(800*time.Millisecond),
		chromedp.Location(&finalURL),
	); err != nil {
		return "", fmt.Errorf("browser navigation failed: %w", err)
	}
	if u, err := url.Parse(finalURL); err == nil {
		if err := rejectUnsafeURL(u); err != nil {
			return "", err
		}
	}

	if config.IsRedRockNewInventory(urlStr) {
		var cards string
		err := chromedp.Run(timeoutCtx, chromedp.PollFunction(redRockCards, &cards, chromedp.WithPollingInterval(150*time.Millisecond)))
		if err != nil {
			// An HTTP 200 can be a challenge page. Check only the main document
			// after waiting, since ordinary inventory pages can embed reCAPTCHA.
			var challenge bool
			if check := chromedp.Run(timeoutCtx, chromedp.Evaluate(`document.baseURI.startsWith("https://www.google.com/recaptcha/challengepage/")`, &challenge)); check == nil && challenge {
				return "", fmt.Errorf("Red Rock returned a reCAPTCHA challenge instead of inventory")
			}
			return "", fmt.Errorf("waiting for all Red Rock listings and the end marker: %w", err)
		}
		return cards, nil
	}

	waitForListSelector := func() {
		// Keep selector waits short so missing selectors don't consume most of the render timeout.
		if len(site.ListPage.WaitSelectors) == 0 {
			return
		}
		waitCtx, waitCancel := context.WithTimeout(timeoutCtx, 4*time.Second)
		defer waitCancel()
		if waitErr:=chromedp.Run(waitCtx, chromedp.WaitVisible(site.ListPage.WaitSelectors[0], chromedp.ByQuery));waitErr!=nil {
            RecordDiagnostic(ctx,model.DiagnosticEvent{Stage:"selector_wait",Method:"chrome",URL:urlStr,Message:site.ListPage.WaitSelectors[0]+": "+waitErr.Error()})
        }
	}
	waitForListSelector()

	scrollToBottom := func() error {
		if !site.ListPage.Pagination.InfiniteScroll {
			return nil
		}
		scrollAttempts := site.ListPage.Pagination.ScrollMaxAttempts
		if scrollAttempts <= 0 {
			scrollAttempts = 8
		}
		tasks := make([]chromedp.Action, 0, scrollAttempts*2)
		for i := 0; i < scrollAttempts; i++ {
			tasks = append(tasks, chromedp.Evaluate(`window.scrollTo(0, document.body.scrollHeight)`, nil), chromedp.Sleep(700*time.Millisecond))
		}
		return chromedp.Run(timeoutCtx, tasks...)
	}

	clickLoadMoreUntilExhausted := func() error {
		loadMoreSelector := strings.TrimSpace(site.ListPage.Pagination.LoadMoreSelector)
		if loadMoreSelector == "" {
			if strings.EqualFold(site.ListPage.Pagination.Type, "load_more") || strings.EqualFold(site.ListPage.Pagination.Type, "loadmore") {
				loadMoreSelector = site.ListPage.Pagination.NextSelector
			}
		}

		maxClicks := site.ListPage.Pagination.ClickMaxAttempts
		if maxClicks <= 0 {
			maxClicks = 20
		}

		lastCount := -1
		cardSelector := strings.TrimSpace(site.ListPage.CardSelector)
		for i := 0; i < maxClicks; i++ {
			before := -1
			if cardSelector != "" {
				countJS := fmt.Sprintf(`document.querySelectorAll(%q).length`, cardSelector)
				if err := chromedp.Run(timeoutCtx, chromedp.Evaluate(countJS, &before)); err != nil {
					before = -1
				}
			}
			var clicked bool
			clickJS := ""
			if loadMoreSelector != "" {
				clickJS = fmt.Sprintf(`(() => {
					const btn = document.querySelector(%q);
					if (!btn) return false;
					const style = window.getComputedStyle(btn);
					if (style.display === "none" || style.visibility === "hidden") return false;
					if (btn.disabled || btn.getAttribute("aria-disabled") === "true") return false;
					btn.scrollIntoView({behavior: "instant", block: "center"});
					btn.click();
					return true;
				})()`, loadMoreSelector)
			} else {
				// Auto-detect "load more" controls when a selector is not provided.
				clickJS = `(() => {
					const candidates = Array.from(document.querySelectorAll('button, a, [role="button"]'));
					const re = /(load|show|view)\s+more|more\s+(results|vehicles|inventory|cars|listings)/i;
					for (const el of candidates) {
						const text = (el.textContent || '').trim();
						if (!re.test(text)) continue;
						const style = window.getComputedStyle(el);
						if (style.display === "none" || style.visibility === "hidden") continue;
						if (el.disabled || el.getAttribute("aria-disabled") === "true") continue;
						el.scrollIntoView({behavior: "instant", block: "center"});
						el.click();
						return true;
					}
					return false;
				})()`
			}
			if err := chromedp.Run(timeoutCtx, chromedp.Evaluate(clickJS, &clicked)); err != nil || !clicked {
				break
			}
			if err := chromedp.Run(timeoutCtx, chromedp.Sleep(900*time.Millisecond)); err != nil {
				break
			}
			waitForListSelector()
			if err := scrollToBottom(); err != nil {
				return err
			}
			if cardSelector == "" {
				continue
			}
			after := -1
			countJS := fmt.Sprintf(`document.querySelectorAll(%q).length`, cardSelector)
			if err := chromedp.Run(timeoutCtx, chromedp.Evaluate(countJS, &after)); err != nil {
				continue
			}
			if after <= before || after == lastCount {
				break
			}
			lastCount = after
		}
		return nil
	}

	capturePage := func() (string, error) {
		if err := scrollToBottom(); err != nil {
			return "", err
		}
		tasks := []chromedp.Action{}
		var pageHTML string
		tasks = append(tasks, chromedp.OuterHTML("html", &pageHTML, chromedp.ByQuery))
		if err := chromedp.Run(timeoutCtx, tasks...); err != nil {
			return "", err
		}
		return pageHTML, nil
	}

	capPages := site.ListPage.Pagination.MaxPages
	if capPages < 1 {
		capPages = 1
	}
	pages := make([]string, 0, capPages)
	pageHTML, err := capturePage()
	if err != nil {
		return "", fmt.Errorf("browser render failed: %w", err)
	}
	pages = append(pages, pageHTML)

	if err := clickLoadMoreUntilExhausted(); err == nil {
		if pageHTML, err = capturePage(); err == nil {
			pages[0] = pageHTML
		}
	}

	if site.ListPage.Pagination.Type == "next" && site.ListPage.Pagination.NextSelector != "" && site.ListPage.Pagination.MaxPages > 1 {
		nextClickJS := fmt.Sprintf(`(() => {
			const next = document.querySelector(%q);
			if (!next) return false;
			next.scrollIntoView({behavior: "instant", block: "center"});
			next.click();
			return true;
		})()`, site.ListPage.Pagination.NextSelector)

		for page := 2; page <= site.ListPage.Pagination.MaxPages; page++ {
			var clicked bool
			if err := chromedp.Run(timeoutCtx, chromedp.Evaluate(nextClickJS, &clicked)); err != nil || !clicked {
				break
			}
			if err := chromedp.Run(timeoutCtx, chromedp.Sleep(700*time.Millisecond)); err != nil {
				break
			}
			waitForListSelector()
			pageHTML, err := capturePage()
			if err != nil {
				break
			}
			pages = append(pages, pageHTML)
		}
	}

	html := strings.Join(pages, "\n")
	select {
	case <-timeoutCtx.Done():
		return "", timeoutCtx.Err()
	default:
	}
	return html, nil
}
