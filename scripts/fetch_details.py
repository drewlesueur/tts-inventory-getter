#!/usr/bin/env python3
"""
fetch_details.py — Fetch multiple detail pages in ONE Camoufox session.

Reads a JSON array of URLs from stdin, opens a single Camoufox browser, navigates
to each URL reusing the same browser (fast — one launch for N pages), and streams
results as NDJSON so a caller that kills us on deadline keeps everything fetched
so far.

Usage:  echo '["url1","url2"]' | python3.11 fetch_details.py [datadome_cookie]

Stdout: one JSON object per line:
  {"url": "...", "html": "..."}   as each page completes
  {"done": true, "cookie": "..."} final line on clean exit
Stderr: debug info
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



def emit(obj):
    print(json.dumps(obj))
    sys.stdout.flush()


def is_blocked(html: str) -> bool:
    if "captcha-delivery.com" in html:
        return True
    if len(html) < 4000 and "Please enable JS and disable any ad blocker" in html:
        return True
    # Cloudflare firewall/challenge shell — served with HTTP 200 through a browser.
    if 'id="cf-error-details"' in html or "Attention Required! | Cloudflare" in html:
        return True
    if len(html) < 20000 and "Just a moment..." in html and "/cdn-cgi/challenge-platform/" in html:
        return True
    return False


def _proxy_from_env():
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
    """AsyncCamoufox with a pre-generated fingerprint (bypasses headless-server
    screen-detection that breaks browserforge header generation). Honors
    SCRAPER_PROXY for residential-proxy routing."""
    print("SCRAPE_PROGRESS camoufox_slot_acquired", file=sys.stderr, flush=True)
    from camoufox.async_api import AsyncCamoufox
    from browserforge.fingerprints import FingerprintGenerator, Screen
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
        print(f"[details] using proxy {proxy['server']}", file=sys.stderr)
    print("SCRAPE_PROGRESS camoufox_create_manager", file=sys.stderr, flush=True)
    manager = AsyncCamoufox(**kwargs)
    print("SCRAPE_PROGRESS camoufox_start_browser", file=sys.stderr, flush=True)
    return manager


DETAIL_HEADERS = {
    "User-Agent": ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
                   "(KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"),
    "Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
    "Accept-Language": "en-US,en;q=0.9",
}


def curl_fetch_one(url, cookie=""):
    """Fast detail fetch via curl_cffi (Chrome TLS). Returns (url, html|None)."""
    try:
        from curl_cffi import requests as cffi
        s = cffi.Session(impersonate="chrome124")
        headers = dict(DETAIL_HEADERS)
        if cookie:
            headers["Cookie"] = f"datadome={cookie}"
        r = s.get(url, headers=headers, timeout=30)
        diagnostic("curl_cffi_details", url, r.status_code, str(r.url), r.text)
        if r.status_code < 400 and not is_blocked(r.text):
            return url, r.text
    except Exception as e:
        print(f"[details] curl_cffi err {url}: {e}", file=sys.stderr)
    return url, None


async def camoufox_fetch(urls):
    """Render the given (DataDome-blocked) detail URLs in one Camoufox session."""
    results, dd_cookie = {}, ""
    from browser_slot import guarded_async_browser

    async with guarded_async_browser(new_camoufox) as browser:
        print("SCRAPE_PROGRESS camoufox_open_tab", file=sys.stderr, flush=True)
        page = await browser.new_page()
        print("SCRAPE_PROGRESS camoufox_tab_ready", file=sys.stderr, flush=True)
        from urllib.parse import urlparse
        try:
            first = urlparse(urls[0])
            await page.goto(f"{first.scheme}://{first.netloc}/", wait_until="domcontentloaded", timeout=30000)
            for _ in range(5):
                await asyncio.sleep(2)
                if not is_blocked(await page.content()):
                    break
        except Exception as e:
            print(f"[details] warm-up skipped: {e}", file=sys.stderr)

        for i, url in enumerate(urls):
            try:
                response = await page.goto(url, wait_until="domcontentloaded", timeout=30000)
                html = ""
                for _ in range(6):
                    await asyncio.sleep(2)
                    html = await page.content()
                    if not is_blocked(html):
                        break
                try:
                    await page.wait_for_selector(".vdp-info-block__info-item-title", timeout=10000)
                except Exception:
                    pass
                try:
                    await page.wait_for_load_state("networkidle", timeout=6000)
                except Exception:
                    pass
                results[url] = await page.content()
                diagnostic("camoufox_details", url, response.status if response else 0, page.url, results[url])
                emit({"url": url, "html": results[url]})
                print(f"[details] camoufox {i+1}/{len(urls)} ok {url}", file=sys.stderr)
            except Exception as e:
                print(f"[details] camoufox FAILED {url}: {e}", file=sys.stderr)
                results[url] = ""
                emit({"url": url, "html": ""})
        try:
            cookies = await page.context.cookies()
            dd_cookie = next((c["value"] for c in cookies if c["name"] == "datadome"), "")
        except Exception:
            pass
    return results, dd_cookie


async def brave_cdp_fetch(urls):
    """Fetch urls through an already-running Brave/Chrome with a CDP debug port,
    reusing one tab for the whole batch. Returns {url: html} for successes only;
    silently returns {} when no debuggable browser is listening."""
    import os
    import urllib.request

    cdp = os.environ.get("BRAVE_CDP_URL", "http://localhost:9222")
    try:
        urllib.request.urlopen(f"{cdp}/json/version", timeout=2)
    except Exception:
        return {}
    try:
        from playwright.async_api import async_playwright
        from browser_slot import guarded_async_browser
    except ImportError:
        return {}

    results = {}
    print(f"[details] brave: fetching {len(urls)} via user browser at {cdp}", file=sys.stderr)
    try:
        async with guarded_async_browser(async_playwright) as p:
            browser = await p.chromium.connect_over_cdp(cdp)
            ctx = browser.contexts[0] if browser.contexts else await browser.new_context()
            page = await ctx.new_page()
            try:
                for i, url in enumerate(urls):
                    try:
                        # Slow dealer sites through the VPN tunnel routinely take
                        # 30-40s to domcontentloaded; 45s cut them off at the edge.
                        resp = await page.goto(url, wait_until="domcontentloaded", timeout=90000)
                        await page.wait_for_timeout(2500)
                        html = await page.content()
                        status = resp.status if resp else 0
                        diagnostic("brave_cdp_details", url, status, page.url, html)
                        if status < 400 and not is_blocked(html):
                            results[url] = html
                            print(f"[details] brave {i+1}/{len(urls)} ok {url}", file=sys.stderr)
                        else:
                            print(f"[details] brave {i+1}/{len(urls)} blocked status={status} {url}", file=sys.stderr)
                    except Exception as e:
                        print(f"[details] brave FAILED {url}: {e}", file=sys.stderr)
            finally:
                await page.close()
    except Exception as e:
        print(f"[details] brave error: {e}", file=sys.stderr)
    return results


async def fetch_all(urls, cookie=""):
    import concurrent.futures
    import functools
    results = {}
    blocked = []

    # 1. Fast path: curl_cffi concurrently (non-DataDome sites need no browser).
    print("SCRAPE_PROGRESS detail_http_requests", file=sys.stderr, flush=True)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as ex:
        for url, html in ex.map(functools.partial(curl_fetch_one, cookie=cookie), urls):
            if html:
                results[url] = html
                emit({"url": url, "html": html})
            else:
                blocked.append(url)
    print(f"[details] curl_cffi got {len(results)}/{len(urls)}; {len(blocked)} need browser", file=sys.stderr)

    # 1.5. User's VPN'd browser over CDP, one session for the batch. The only
    # path into sites that firewall this machine's IP (see fetch_page.py).
    if blocked:
        print("SCRAPE_PROGRESS detail_browser_requests", file=sys.stderr, flush=True)
        got = await brave_cdp_fetch(blocked)
        for url, html in got.items():
            results[url] = html
            emit({"url": url, "html": html})
        blocked = [u for u in blocked if u not in got]
        if got:
            print(f"[details] brave got {len(got)}; {len(blocked)} still blocked", file=sys.stderr)

    # 2. Slow path: Camoufox only for URLs that were blocked/failed.
    dd_cookie = ""
    if blocked:
        print("SCRAPE_PROGRESS detail_camoufox_requests", file=sys.stderr, flush=True)
        try:
            import camoufox.async_api  # noqa: F401
            cam_results, dd_cookie = await camoufox_fetch(blocked)
            results.update(cam_results)
        except ImportError:
            print("[details] camoufox not installed; leaving blocked urls empty", file=sys.stderr)
            for u in blocked:
                results.setdefault(u, "")

    return results, dd_cookie


def main():
    import os
    cookie = sys.argv[1] if len(sys.argv) > 1 else os.environ.get("DATADOME_COOKIE", "")
    raw = sys.stdin.read().strip()
    if not raw:
        emit({"error": "no urls on stdin"})
        sys.exit(1)
    try:
        urls = json.loads(raw)
    except Exception as e:
        emit({"error": f"bad json input: {e}"})
        sys.exit(1)
    if not isinstance(urls, list) or not urls:
        emit({"error": "expected non-empty JSON array of urls"})
        sys.exit(1)

    results, dd_cookie = asyncio.run(fetch_all(urls, cookie))
    fetched = sum(1 for v in results.values() if v and v.strip())
    if fetched == 0:
        # Zero pages out of a non-empty batch is an environment failure (missing
        # curl_cffi/camoufox, or every fetch path blocked) — returning cleanly
        # here made the caller ship items with silently-empty detail fields.
        emit({"error": f"0/{len(urls)} detail pages fetched — python deps missing or all fetch paths blocked"})
        sys.exit(1)
    emit({"done": True, "cookie": dd_cookie})


if __name__ == "__main__":
    main()
