"""Per-probe Atlas comparison of the bench variants: compare.py atlas-probes.csv outdir variant..."""
import csv, json, math, os, sys

def num(s):
    try:
        v = float(s)
    except (TypeError, ValueError):
        return None
    return v if math.isfinite(v) else None

def km(a, b, c, d):
    a, b, c, d = map(math.radians, (a, b, c, d))
    h = math.sin((c - a) / 2) ** 2 + math.cos(a) * math.cos(c) * math.sin((d - b) / 2) ** 2
    return 2 * 6371 * math.asin(min(1, math.sqrt(h)))

def load(path):
    out = {}
    with open(path, encoding="utf-8") as f:
        for line in f:
            ip, sep, rest = line.rstrip("\n").partition(": ")
            if line.startswith("summary:"):
                break
            if sep:
                out[ip] = json.loads(rest) if rest.startswith("{") else {}
    return out

def main(atlas, outdir, variants):
    with open(atlas, encoding="utf-8", newline="") as f:
        probes = list(csv.DictReader(f))
    res = {}
    width = max(map(len, variants + ["no-arin-layer"])) + 1
    # base and prod first, the others in the order given
    for v in sorted(variants, key=lambda n: {"base": 0, "prod": 1}.get(n, 2)):
        path = os.path.join(outdir, v, "lookup.txt")
        if not os.path.exists(path):
            continue
        rec = load(path)
        country, city, ncountry, ncity, answered = {}, {}, 0, 0, 0
        for i, p in enumerate(probes):
            r = rec.get(p["ip"], {})
            want = p["country"].strip().upper()
            if len(want) == 2:
                ncountry += 1
                country[i] = str(r.get("country_code", "")).strip().upper() == want
            lat, lon = num(p["lat"]), num(p["lon"])
            if lat is not None and lon is not None and abs(lat) <= 90 and abs(lon) <= 180:
                ncity += 1
                y, x = num(r.get("latitude")), num(r.get("longitude"))
                has = bool(str(r.get("city_name", "")).strip()) and y is not None and x is not None
                answered += has
                city[i] = has and km(lat, lon, y, x) <= 50
        right_c, right_t = sum(country.values()), sum(city.values())
        res[v] = (country, city, rec)
        print(f"{v:{width}} country {right_c}/{ncountry} = {100 * right_c / max(ncountry, 1):.2f}%   "
              f"city {right_t}/{ncity} = {100 * right_t / max(ncity, 1):.2f}%   "
              f"answered {answered}, precision {100 * right_t / max(answered, 1):.2f}%")
        with open(os.path.join(outdir, v, "eval.json"), encoding="utf-8") as f:
            ev = json.load(f)
        mine = (round(100 * right_c / max(ncountry, 1), 2), round(100 * right_t / max(ncity, 1), 2), answered)
        theirs = (ev.get("atlas_country_pct", 0), ev.get("atlas_city_pct", 0), ev.get("atlas_city_answered", 0))
        if abs(mine[0] - theirs[0]) > 0.011 or abs(mine[1] - theirs[1]) > 0.011 or mine[2] != theirs[2]:
            print(f"  WARNING {v}: this script {mine} differs from mmdbbuilder eval {theirs}")
    if "base" not in res:
        print("no base result: no pair comparison")
        return
    print("\nagainst base (+right: wrong in base, right here; -lost: the reverse)")
    for v, (country, city, rec) in res.items():
        if v == "base":
            continue
        parts, rows = [], []
        for label, mine, base in (("country", country, res["base"][0]), ("city", city, res["base"][1])):
            won = [i for i in mine if mine[i] and not base[i]]
            lost = [i for i in mine if base[i] and not mine[i]]
            parts.append(f"{label} +{len(won)} / -{len(lost)}")
            for sign, ids in (("+", won), ("-", lost)):
                for i in ids:
                    p = probes[i]
                    a, b = res["base"][2].get(p["ip"], {}), rec.get(p["ip"], {})
                    rows.append([label, sign, p["ip"], p["country"], p["lat"], p["lon"]] + [
                        str(r.get(k, "")) for r in (a, b) for k in ("country_code", "city_name", "city_source")])
        print(f"{v:{width}} " + "   ".join(parts))
        with open(os.path.join(outdir, v, "diff.tsv"), "w", encoding="utf-8", newline="") as f:
            w = csv.writer(f, delimiter="\t")
            w.writerow("score sign ip probe_country lat lon base_country base_city base_source country city source".split())
            w.writerows(rows)

if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2], sys.argv[3:])
