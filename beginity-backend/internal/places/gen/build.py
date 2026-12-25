#!/usr/bin/env python3
"""Builds places.tsv.gz, the list of towns and cities behind the location picker.

Sources (both carry GeoNames data, https://www.geonames.org, licensed CC BY 4.0, which asks
for credit wherever the data is used):
  * the "geonamescache" Python package: cities1000.json (every place with 1,000 people or
    more) and countries.json
  * the "cities.json" npm package: admin1.json (names of states and provinces)

Usage:
  python3 build.py <cities1000.json> <countries.json> <admin1.json> <out places.tsv.gz>

Each line of the output is "<search key>\\t<label>", most populous first. The label is what
people see and what is stored: "Pune, India", or "Springfield, Illinois, United States"
where a country has more than one place of that name. The search key is the label in plain
lowercase letters, plus the other names a town is known by (Bangalore for Bengaluru).
"""
import gzip
import json
import re
import sys
import unicodedata
from collections import Counter


def fold(text: str) -> str:
    text = unicodedata.normalize("NFKD", text)
    text = "".join(ch for ch in text if not unicodedata.combining(ch))
    text = text.replace("ı", "i").replace("ł", "l").replace("ø", "o").replace("đ", "d").replace("ß", "ss").replace("æ", "ae").replace("œ", "oe")
    return re.sub(r"[^a-z0-9]+", " ", text.lower()).strip()


def main(cities_path: str, countries_path: str, admin1_path: str, out_path: str) -> None:
    cities = list(json.load(open(cities_path, encoding="utf-8")).values())
    countries = {c["iso"]: c["name"] for c in json.load(open(countries_path, encoding="utf-8")).values()}
    regions = {a["code"]: a["name"] for a in json.load(open(admin1_path, encoding="utf-8"))}

    cities = [c for c in cities if c.get("name") and c.get("countrycode") in countries]
    cities.sort(key=lambda c: (-int(c.get("population") or 0), c["name"]))
    same_name = Counter((fold(c["name"]), c["countrycode"]) for c in cities)

    seen: set[str] = set()
    lines: list[str] = []
    for c in cities:
        name, country = c["name"].strip(), countries[c["countrycode"]]
        region = regions.get(f'{c["countrycode"]}.{c.get("admin1code", "")}', "")
        parts = [name]
        if same_name[(fold(name), c["countrycode"])] > 1 and region and fold(region) != fold(name):
            parts.append(region)
        if fold(country) != fold(name):
            parts.append(country)
        label = ", ".join(parts)
        if "\t" in label or len(label) > 100 or label.lower() in seen:
            continue  # the most populous place keeps a label two places would share
        seen.add(label.lower())
        key = fold(label)
        people = int(c.get("population") or 0)
        if people >= 15_000:
            # Other names in Latin letters: former and English names, and airport-style codes.
            # Kept for towns of 15,000 people or more (below that they are mostly noise), with
            # more room for big cities, which have the names people actually still use.
            room = 600 if people >= 100_000 else 200
            extra = []
            for alt in c.get("alternatenames") or []:
                alt_key = fold(alt)
                if 3 <= len(alt_key) <= 30 and alt.isascii() and alt_key not in key and alt_key not in extra:
                    extra.append(alt_key)
                if sum(len(e) + 1 for e in extra) > room:
                    break
            if extra:
                key += " | " + " ".join(extra)
        lines.append(f"{key}\t{label}")

    with gzip.GzipFile(out_path, "wb", compresslevel=9, mtime=0) as out:
        out.write(("\n".join(lines) + "\n").encode("utf-8"))
    print(f"{len(lines)} places written to {out_path}")


if __name__ == "__main__":
    main(*sys.argv[1:5])
