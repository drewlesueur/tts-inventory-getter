#!/usr/bin/env python3
"""
fetch_page.py — Fetch a page bypassing DataDome.

Strategy 1 (fast):    curl_cffi  — Chrome TLS + HTTP/2 fingerprint with existing cookie
Strategy 2 (fallback): Camoufox  — Firefox with C++ level patches, bypasses DataDome
                                     without any cookie or proxy

Usage: python3.11 fetch_page.py <url> [datadome_cookie]

Stdout: JSON {"html": "...", "cookie": "refreshed_datadome_value", "status": 200}
Stderr: debug info
Exit 0 on success, 1 on failure.
"""
import sys
import json
import asyncio

def diagnostic(method, source_url, status=0, final_url="", html="", message=""):
    try:
        # This is diagnostic output only; never include cookies or response bodies.
        import hashlib
        from urllib.parse import urlsplit, urlunsplit
        def safe_url(value):
            try:
                u = urlsplit(value)
                host = u.hostname or ""
                if u.port:
                    host += ":" + str(u.port)
                return urlunsplit((u.scheme, host, u.path, "", ""))
            except Exception:
                return "[invalid URL]"
        markers = ("sorry, you have been blocked", "cf-chl-", "captcha-delivery.com", "access denied", "verify you are human")
        lower = html[:262144].lower()
        event = {"stage": "http_response" if status else "fetch_observation", "method": method,
                 "url": safe_url(source_url), "finalUrl": safe_url(final_url), "httpStatus": status,
                 "bytes": len(html.encode("utf-8")), "blockMarker": next((m for m in markers if m in lower), ""),
                 "bodySha256": hashlib.sha256(html.encode("utf-8")).hexdigest() if html else "",
                 "message": message}
        print("SCRAPE_DIAGNOSTIC " + json.dumps(event), file=sys.stderr)
    except Exception:
        pass  # Observation failures must not change the fetch result.


url    = sys.argv[1] if len(sys.argv) > 1 else ""
cookie = sys.argv[2] if len(sys.argv) > 2 else ""

if not url:
    print(json.dumps({"error": "url required"}))
    sys.exit(1)

CHROME_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "
    "AppleWebKit/537.36 (KHTML, like Gecko) "
    "Chrome/124.0.0.0 Safari/537.36"
)

HEADERS = {
    "User-Agent": CHROME_UA,
    "Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
    "Accept-Language": "en-US,en;q=0.9",
    "sec-ch-ua": '"Chromium";v="124", "Google Chrome";v="124", "Not-A.Brand";v="99"',
    "sec-ch-ua-mobile": "?0",
    "sec-ch-ua-platform": '"Windows"',
    "sec-fetch-dest": "document",
    "sec-fetch-mode": "navigate",
    "sec-fetch-site": "none",
    "sec-fetch-user": "?1",
    "upgrade-insecure-requests": "1",
}


def is_blocked(html: str) -> bool:
    # captcha-delivery.com is the only reliable DataDome block marker. A real page
    # can mention "datadome"/"captcha" benignly, so don't use those as a heuristic.
    if "captcha-delivery.com" in html:
        return True
    if len(html) < 4000 and "Please enable JS and disable any ad blocker" in html:
        return True
    # Cloudflare firewall/challenge pages. These come back with HTTP 200 through a
    # browser, so status alone can't catch them. Markers are CF's own error shell,
    # which a real dealer page never contains.
    if 'id="cf-error-details"' in html or "Attention Required! | Cloudflare" in html:
        return True
    # 2026-09-29: the cap was 20000, but hornemazdaavondale's interstitial is
    # ~28KB — it sailed through as a valid page, so the challenge wait never ran
    # and the scrape reported "no inventory found" instead of clearing it. Real
    # dealer SRPs run to hundreds of KB (horne's is 2.27MB), and both markers
    # together never appear on one, so a much looser cap is still safe.
    if len(html) < 200000 and "Just a moment..." in html and "/cdn-cgi/challenge-platform/" in html:
        return True
    return False


def _proxy_from_env():
    """Parse SCRAPER_PROXY (http://user:pass@host:port) into camoufox's proxy dict."""
    import os
    from urllib.parse import urlparse
    raw = os.environ.get("SCRAPER_PROXY", "").strip()
    if not raw:
        return None
    u = urlparse(raw)
    proxy = {"server": f"{u.scheme}://{u.hostname}:{u.port}"}
    if u.username:
        proxy["username"] = u.username
    if u.password:
        proxy["password"] = u.password
    return proxy


def new_camoufox():
    """Build an AsyncCamoufox with a pre-generated browserforge fingerprint.

    On headless servers camoufox's automatic screen detection (get_monitors)
    can produce a screen constraint that browserforge can't satisfy
    ("No headers based on this input can be generated"). Generating the
    fingerprint ourselves (no screen constraint) bypasses that.

    Set SCRAPER_PROXY to route through a residential proxy — required when the
    server's datacenter IP is blocked by DataDome (hard 500 / interactive challenge).
    """
    print("SCRAPE_PROGRESS camoufox_slot_acquired", file=sys.stderr, flush=True)
    from camoufox.async_api import AsyncCamoufox
    from browserforge.fingerprints import FingerprintGenerator, Screen
    # device="desktop" + a desktop-sized screen guarantees the site serves its
    # desktop layout (a mobile fingerprint would yield different selectors → 0 cards).
    print("SCRAPE_PROGRESS camoufox_init_fingerprint", file=sys.stderr, flush=True)
    generator = FingerprintGenerator(
        browser="firefox",
        os=("windows", "macos", "linux"),
        device="desktop",
        screen=Screen(min_width=1280, min_height=720),
    )
    print("SCRAPE_PROGRESS camoufox_generate_fingerprint", file=sys.stderr, flush=True)
    fp = generator.generate()
    kwargs = {"headless": True, "fingerprint": fp, "i_know_what_im_doing": True}
    proxy = _proxy_from_env()
    if proxy:
        kwargs["proxy"] = proxy
        print(f"[camoufox] using proxy {proxy['server']}", file=sys.stderr)
    print("SCRAPE_PROGRESS camoufox_create_manager", file=sys.stderr, flush=True)
    manager = AsyncCamoufox(**kwargs)
    print("SCRAPE_PROGRESS camoufox_start_browser", file=sys.stderr, flush=True)
    return manager


# ── Strategy 1: curl_cffi (fast, uses existing cookie) ───────────────────────
def try_curl_cffi(url: str, cookie: str):
    try:
        from curl_cffi import requests as cffi
    except ImportError:
        diagnostic("curl_cffi", url, message="dependency unavailable: curl_cffi")
        return None, None

    session = cffi.Session(impersonate="chrome124")
    headers = dict(HEADERS)
    if cookie:
        headers["Cookie"] = f"datadome={cookie}"

    try:
        # Separate connect and read budgets. A browser-extension VPN only
        # proxies traffic inside the browser, so when a host is reachable *only*
        # through it this client cannot connect at all — and a single 30s budget
        # burned 30s on every page before falling through to Brave, which is
        # most of why a 4-page CarsForSale walk took 28 minutes on 2026-09-28.
        # Connect fails fast; reads still get the full budget.
        print("SCRAPE_PROGRESS http_request", file=sys.stderr, flush=True)
        resp = session.get(url, headers=headers, timeout=(6, 30))
    except TypeError:
        resp = session.get(url, headers=headers, timeout=30)
    except Exception as e:
        print(f"[curl_cffi] error: {e}", file=sys.stderr)
        return None, None

    diagnostic("curl_cffi", url, resp.status_code, str(resp.url), resp.text)
    new_cookie = resp.cookies.get("datadome", "")

    if resp.status_code >= 400 or is_blocked(resp.text):
        print(f"[curl_cffi] blocked/error status={resp.status_code}", file=sys.stderr)
        return None, None

    print("[curl_cffi] ✓ success", file=sys.stderr)
    return resp.text, new_cookie or cookie


# ── Strategy 1.5: user's own browser over CDP (rides its VPN extension) ──────
def try_brave_cdp(url: str):
    """Fetch through an already-running Brave/Chrome with --remote-debugging-port.

    Some dealer platforms (DealerCenter behind Cloudflare, the Azure-IIS
    DealerCarSearch hosts) firewall both non-US IPs and datacenter/VPN ranges,
    so neither curl_cffi nor Camoufox from this machine's IP can get in. The
    user's browser with a VPN extension exits through an IP those sites accept,
    and browser-extension VPNs only proxy traffic inside that browser — so we
    ride it via CDP. Skipped silently when no debug port is listening.
    """
    import os
    import urllib.request

    cdp = os.environ.get("BRAVE_CDP_URL", "http://localhost:9222")
    print("SCRAPE_PROGRESS browser_check", file=sys.stderr, flush=True)
    try:
        urllib.request.urlopen(f"{cdp}/json/version", timeout=2)
    except Exception:
        diagnostic("brave_cdp", url, message="debug browser unavailable")
        return None, None  # no debuggable browser running — not an error

    try:
        from playwright.sync_api import sync_playwright
        from browser_slot import guarded_sync_browser
    except ImportError:
        print("[brave] playwright not installed", file=sys.stderr)
        return None, None

    print(f"[brave] fetching via user browser at {cdp}", file=sys.stderr)
    try:
        print("SCRAPE_PROGRESS browser_connect", file=sys.stderr, flush=True)
        with guarded_sync_browser(sync_playwright) as p:
            browser = p.chromium.connect_over_cdp(cdp)
            ctx = browser.contexts[0] if browser.contexts else browser.new_context()
            page = ctx.new_page()
            try:
                # Chrome throttles timers in background tabs, so async inventory
                # widgets (DealerCenter's DWS_Async_Vehicle_Listing, for one) never
                # fire their render and page.content() returns a card-less shell.
                # Foregrounding the tab is what makes them hydrate.
                try:
                    page.bring_to_front()
                except Exception:
                    pass
                # Slow dealer sites through the VPN tunnel routinely take 30-40s
                # to domcontentloaded; 45s cut them off at the edge.
                print("SCRAPE_PROGRESS browser_navigation", file=sys.stderr, flush=True)
                resp = page.goto(url, wait_until="domcontentloaded", timeout=90000)
                page.wait_for_timeout(5000)

                def content():
                    """page.content() throws while a navigation is in flight.

                    Cloudflare's interstitial redirects itself, so a naive call
                    raises "Unable to retrieve content because the page is
                    navigating" and we'd abandon a browser that was about to be
                    let through. Settle the page first, then retry.
                    """
                    for attempt in range(4):
                        try:
                            return page.content()
                        except Exception as exc:
                            if "navigating" not in str(exc):
                                raise
                            try:
                                page.wait_for_load_state("domcontentloaded", timeout=15000)
                            except Exception:
                                page.wait_for_timeout(2000)
                    return page.content()

                html = content()
                status = resp.status if resp else 0
                # Cloudflare answers the navigation with 403 and its "Just a
                # moment..." interstitial, then swaps in the real page a few
                # seconds later — the navigation's status stays 403 either way.
                # So wait for the challenge to clear and judge by content.
                # 2026-09-24: 10 rounds (~25s) was too short — hornemazdaavondale
                # sat on the interstitial at 25s and served the real page at 60s,
                # so every Cloudflare site failed at ~20s. Only challenged pages
                # pay this wait; a clear page breaks on the first check.
                print("SCRAPE_PROGRESS browser_challenge_check", file=sys.stderr, flush=True)
                for _ in range(32):
                    if not is_blocked(html):
                        break
                    page.wait_for_timeout(2500)
                    html = content()

                # Client-side inventory apps (DealerCenter's dws-* widgets)
                # render their listings after load, so the flat 5s wait above
                # returns a card-less shell: signatureautoutah came back with 0
                # cards while the same page hand-fetched has 424. Wait for the
                # DOM to stop growing rather than guess a fixed delay — a page
                # that is already settled costs one extra poll.
                # Require two consecutive unchanged reads: this page pauses
                # mid-render, so breaking on the first stable size returned a
                # 475KB half-hydrated document with 0 cards where the settled
                # page is 652KB with 20.
                print("SCRAPE_PROGRESS browser_content_stabilization", file=sys.stderr, flush=True)
                prev, stable = -1, 0
                for _ in range(20):
                    size = len(html)
                    stable = stable + 1 if size == prev else 0
                    if stable >= 2:
                        break
                    prev = size
                    page.wait_for_timeout(2000)
                    html = content()

                # Lazy-rendering SRPs (usedvwaudi's React list renders ~50 of
                # 533) only fill in as the page is scrolled, so a settled
                # document is not necessarily a complete one. Drive it to the
                # bottom until the scroll height stops growing — Camoufox
                # already does this; the browser path did not, which is why
                # the same URL yielded 525 one day and exactly 50 the next.
                try:
                    import time as _time

                    print("SCRAPE_PROGRESS browser_scroll", file=sys.stderr, flush=True)
                    scroll_deadline = _time.monotonic() + 45
                    last_h = -1
                    for _ in range(40):
                        h_now = page.evaluate("document.body.scrollHeight")
                        # Stop on *small* growth, not just zero growth: pages that
                        # lazy-load images (Dealer.com) creep upward forever and
                        # would otherwise burn the whole budget on every page of a
                        # paginated walk, which timed out both Nelson Mazda sites.
                        # Real card loading moves the height in large steps.
                        if last_h > 0 and h_now - last_h < max(500, last_h * 0.02):
                            break
                        if _time.monotonic() > scroll_deadline:
                            print("[brave] scroll budget reached", file=sys.stderr)
                            break
                        last_h = h_now
                        page.evaluate("window.scrollTo(0, document.body.scrollHeight)")
                        page.wait_for_timeout(1200)
                    page.evaluate("window.scrollTo(0, 0)")
                    html = content()
                except Exception as exc:
                    print(f"[brave] scroll skipped: {exc}", file=sys.stderr)
                diagnostic("brave_cdp", url, status, page.url, html)
            finally:
                page.close()
        if is_blocked(html) or (status >= 400 and status != 403):
            print(f"[brave] blocked/error status={status}", file=sys.stderr)
            return None, None
        print("[brave] ✓ success", file=sys.stderr)
        return html, None
    except Exception as e:
        print(f"[brave] error: {e}", file=sys.stderr)
        return None, None


# ── Strategy 2: Camoufox (reliable, C++ level Firefox patches) ───────────────
async def try_camoufox(url: str):
    try:
        from camoufox.async_api import AsyncCamoufox
        from browser_slot import guarded_async_browser
    except ImportError:
        print("[camoufox] not installed: pip install camoufox", file=sys.stderr)
        return None, None

    print("[camoufox] launching Firefox...", file=sys.stderr)
    try:
        print("SCRAPE_PROGRESS camoufox_launch", file=sys.stderr, flush=True)
        async with guarded_async_browser(new_camoufox) as browser:
            print("SCRAPE_PROGRESS camoufox_open_tab", file=sys.stderr, flush=True)
            page = await browser.new_page()
            print("SCRAPE_PROGRESS camoufox_tab_ready", file=sys.stderr, flush=True)

            # Warm-up: hit the site root first so DataDome establishes a trusted
            # session, then navigate to the deep page. A cold direct hit to a deep
            # URL can get a hard 500 from the origin even after the JS challenge.
            from urllib.parse import urlparse
            root = "{0.scheme}://{0.netloc}/".format(urlparse(url))
            if root.rstrip("/") != url.rstrip("/"):
                try:
                    print("SCRAPE_PROGRESS camoufox_warmup", file=sys.stderr, flush=True)
                    await page.goto(root, wait_until="domcontentloaded", timeout=30000)
                    for _ in range(5):
                        await asyncio.sleep(2)
                        if not is_blocked(await page.content()):
                            break
                    print("[camoufox] warm-up done, navigating to target", file=sys.stderr)
                except Exception as e:
                    print(f"[camoufox] warm-up skipped: {e}", file=sys.stderr)

            print("SCRAPE_PROGRESS camoufox_navigation", file=sys.stderr, flush=True)
            response = await page.goto(url, wait_until="domcontentloaded")

            # Wait for DataDome to clear (usually instant with Camoufox)
            print("SCRAPE_PROGRESS camoufox_challenge_check", file=sys.stderr, flush=True)
            passed = False
            for attempt in range(8):
                await asyncio.sleep(3)
                content = await page.content()
                if not is_blocked(content):
                    print(f"[camoufox] ✓ passed after {(attempt+1)*3}s", file=sys.stderr)
                    passed = True
                    break
                diagnostic("camoufox", url, response.status if response else 0, page.url, content, "challenge remains")
                print(f"[camoufox] still blocked at {(attempt+1)*3}s...", file=sys.stderr)

            if passed:
                print("SCRAPE_PROGRESS camoufox_card_load", file=sys.stderr, flush=True)
                # Let the initial card grid finish loading before counting.
                try:
                    await page.wait_for_load_state("networkidle", timeout=10000)
                except Exception:
                    pass

                CARD_SEL = ("li.vehicle-snapshot, .vehicle-snapshot, "
                            "[class*=\"vehicle-card\"], article")
                count_js = f"() => document.querySelectorAll('{CARD_SEL}').length"

                # Scroll to trigger lazy-loaded cards. Only stop once the count
                # has stayed the same for several consecutive checks (and is > 0),
                # so we don't bail out mid-load when it momentarily plateaus.
                try:
                    last = -1
                    stable = 0
                    final = 0
                    for i in range(25):
                        await page.evaluate("() => { if (document.body) window.scrollTo(0, document.body.scrollHeight); }")
                        await asyncio.sleep(1.0)
                        count = await page.evaluate(count_js)
                        final = count
                        if count > 0 and count == last:
                            stable += 1
                            if stable >= 4:  # ~4s unchanged → fully loaded
                                break
                        else:
                            stable = 0
                        last = count
                    # scroll back to top so any top-anchored lazy imgs settle
                    await page.evaluate("() => window.scrollTo(0, 0)")
                    try:
                        await page.wait_for_load_state("networkidle", timeout=5000)
                    except Exception:
                        pass
                    print(f"[camoufox] cards after scroll: {final}", file=sys.stderr)
                except Exception as e:
                    print(f"[camoufox] scroll error: {e}", file=sys.stderr)

                content = await page.content()
                diagnostic("camoufox", url, response.status if response else 0, page.url, content)
                cookies = await page.context.cookies()
                dd_cookie = next(
                    (c["value"] for c in cookies if c["name"] == "datadome"), ""
                )
                return content, dd_cookie

    except Exception as e:
        print(f"[camoufox] error: {e}", file=sys.stderr)

    return None, None


# ── Main ──────────────────────────────────────────────────────────────────────
def main():
    # The Go layer sets FETCH_SKIP_HTTP=1 to retry a page whose HTTP response
    # came back as a card-less shell: curl_cffi "succeeds" on client-rendered
    # inventory (DealerCenter dws-*) by returning HTML the cards never render
    # into, so the only useful retry is one that skips straight to a browser.
    import os as _os
    skip_http = _os.environ.get("FETCH_SKIP_HTTP") == "1"

    # Strategy 1: fast path with existing cookie
    if cookie and not skip_http:
        html, new_cookie = try_curl_cffi(url, cookie)
        if html:
            print(json.dumps({"html": html, "cookie": new_cookie or cookie, "status": 200}))
            return

    # Strategy 1.5: the user's VPN'd browser, when one is running with a CDP
    # port. Fast (~8s) and the only strategy that works for sites that firewall
    # this machine's IP outright, so it goes before the Camoufox launch.
    html, _ = try_brave_cdp(url)
    if html:
        print(json.dumps({"html": html, "cookie": cookie, "status": 200}))
        return

    # Strategy 2: Camoufox (works without any cookie, from any IP)
    print("[main] falling back to Camoufox...", file=sys.stderr)
    html, new_cookie = asyncio.run(try_camoufox(url))
    if html:
        print(json.dumps({"html": html, "cookie": new_cookie, "status": 200}))
        return

    print(json.dumps({"error": "all strategies failed"}))
    sys.exit(1)


if __name__ == "__main__":
    main()
