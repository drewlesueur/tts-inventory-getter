"""Test the 15 dashboard entries against a local Inventory Getter server."""
import csv
import json
import os
from pathlib import Path
import tempfile
import urllib.request
import urllib.error
import uuid

SITES = [
    ('Atlanta Used Car Sales', 'https://atlantausedcarsinc.com/inventory?clearall=1'),
    ('Bobby Combs RV Centers', 'https://www.bobbycombsrvcenter.com/inventory'),
    ('Bobby Combs RV Centers', 'https://www.bobbycombsrvcenter.com/inventory'),
    ('Cactus Jacks Auto - Mesa', 'https://www.cactusjacksauto.com/locations/mesa/?utm_source=website&utm_medium=gmb&utm_campaign=location&utm_content=mesa'),
    ('Choice Auto Group Inc', 'https://choiceautout.com/'),
    ('Christensen Truck Sales', 'https://christensentrucksales.com/inventory/'),
    ('D&K Motors', 'https://www.dnkselect.com/pre-owned-cars'),
    ('GB Auto Sales', 'https://www.gbautosales.com/inventory'),
    ('Goliath Auto Sales, LLC', 'https://www.tucsonusedcarsandtrucks.com/pre-owned-cars'),
    ('Mark Miller Subaru South Towne', 'https://www.markmillersubarusouthtowne.com/new-inventory'),
    ('mountainautoslc.com', 'https://mountainautoslc.com/inventory'),
    ('Rev District LLC', 'https://www.utahusedcarfactory.com/inventory'),
    ('SAI AUTO SALES LLC', 'https://www.saiautosale.com/cars-for-sale'),
    ('test dealer', 'https://www.usedvwaudi.com/search-used-cars-near-phoenix'),
    ('Ultimate Powersports - Luxury Used Cars Scottsdale', 'https://www.ultimatepowersportsaz.com/?utm_source=google&utm_medium=organic&utm_campaign=gbp'),
]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def main():
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    folder = Path(tempfile.mkdtemp(prefix="inventory-15-", dir="."))
    print("Results:", folder.resolve(), flush=True)
    run = uuid.uuid4().hex[:10]
    with (folder / "summary.csv").open("w", newline="", encoding="utf-8") as f:
        writer = csv.writer(f)
        writer.writerow(["Row", "Dealer", "URL", "Status", "Vehicles", "Distinct VINs", "Errors", "Message"])
        for i, (dealer, url) in enumerate(SITES, 1):
            print(f"{i:02}/15 {dealer}", end=" ... ", flush=True)
            payload = {"dealershipId": f"local-{run}-{i}", "sourceUrl": url}
            req = urllib.request.Request("http://127.0.0.1:8080/v1/scrape/once-and-result",
                json.dumps(payload).encode(), {"X-Service-Key": os.getenv("LOCAL_SERVICE_KEY", "local-test-key"),
                "Content-Type": "application/json"})
            try:
                try:
                    with opener.open(req, timeout=720) as response:
                        raw = response.read()
                except urllib.error.HTTPError as exc:
                    raw = exc.read()
                data = json.loads(raw)
                (folder / f"{i:02}.json").write_text(json.dumps(data, indent=2), encoding="utf-8")
                result = data.get("result") or {}
                items = result.get("items") or data.get("items") or []
                vins = {str(item.get("vin") or "").strip().upper() for item in items} - {""}
                status = data.get("resultStatus") or result.get("status") or data.get("status", "unknown")
                count = data.get("scrapedInventoryCount", data.get("itemCount", len(items)))
                errors = result.get("errors") or []
                message = result.get("failureReason") or (errors or [{}])[0].get("message") or data.get("error") or data.get("message") or ""
                report = [status, count, len(vins), data.get("errorCount", len(errors)), str(message)[:240]]
            except Exception as exc:
                report = ["request failed", "", "", "", str(exc)[:240]]
            print(f"{report[0]} | vehicles {report[1]} | VINs {report[2]} | {report[-1]}", flush=True)
            writer.writerow([i, dealer, url, *report])
            f.flush()


if __name__ == "__main__":
    main()
