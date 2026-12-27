# openipdata

Free IP geolocation, ASN and IP risk data from [openipdata.org](https://openipdata.org): download the database files and look addresses up locally, or call the free JSON API. No key.

## Install

    pip install openipdata

Python 3.9 or newer.

## Download and look up

    openipdata download              # both files, about 85 MB
    openipdata lookup 8.8.8.8

```python
import openipdata

openipdata.download()                # skips current files if the GitHub API answers
r = openipdata.lookup("8.8.8.8")
if r:
    print(r.get("country", {}).get("iso_code"), r.get("asn", {}).get("autonomous_system_number"))
```

The files are rebuilt twice a day. Run `download()` once a day to stay current. It checks the sha256 of each file against the GitHub release, and skips a current file only when the GitHub API answers. If the API does not answer (outage, rate limit), an existing file is kept and a missing one is downloaded without the check, both with a warning. `openipdata.download(force=True)` or `--force` downloads anyway. Set `GITHUB_TOKEN` to raise GitHub's rate limit; it is sent only to the GitHub API URL. A token GitHub rejects is dropped with a warning.

Every file is tried. If one fails, the raised `OpenIPDataError` has the files that succeeded in `err.result`. If another process replaced the files, call `openipdata.reload()`.

The files go to `~/.cache/openipdata` (or `$XDG_CACHE_HOME/openipdata`, on Windows `%LOCALAPPDATA%\openipdata`). Change it with the `directory` argument, `--dir`, or the `OPENIPDATA_DIR` variable. `--geo` or `--asn` downloads one file. `python -m openipdata` works like the `openipdata` command.

## API: one address

No files needed.

```python
r = openipdata.api("8.8.8.8")
print(r.get("country_code"), r.get("org"), r.get("risk_level"))
```

## API: many addresses

```python
for r in openipdata.api_bulk(["8.8.8.8", "1.1.1.1"]):  # at most 1000 per call
    print(r.get("ip"), r.get("country_code"), r.get("asn"))
```

A row for an address the API cannot answer has an `error` field. HTTP errors are raised as `OpenIPDataError` with a `status`. The API limits how fast one client may send bulk calls; wait and retry after status 429.

## Fields

A field is left out when the value is unknown. It is never guessed by this package.

Local lookup (the database files):

| Field | Meaning |
|---|---|
| `country.iso_code`, `country.names.en` | country |
| `country.is_in_european_union` | EU member |
| `continent.code`, `continent.names.en` | continent |
| `city.names.en` | city (often absent) |
| `location.latitude`, `location.longitude` | coordinates of the city |
| `location.time_zone` | time zone |
| `city_source` | where the city comes from |
| `traits.is_anycast` | present for measured anycast networks |
| `asn.autonomous_system_number` | AS number |
| `asn.autonomous_system_organization` | network organization |
| `asn.name` | short network handle, for example `GOOGLE` |
| `asn.country_code` | country where the network is registered |

The result is `None` when the address is in neither file. The risk data is not in these files; use the API for it.

API:

| Field | Meaning |
|---|---|
| `ip` | the address |
| `country_code`, `country_name`, `continent_code`, `continent_name`, `in_eu` | country and continent |
| `city_name`, `city_source`, `latitude`, `longitude`, `timezone` | place |
| `asn`, `as_name`, `org`, `prefix` | network |
| `connection` | `residential`, `mobile`, `isp`, `business`, `hosting` and others |
| `hosting`, `vpn`, `tor`, `proxy`, `relay`, `botnet`, `abuse`, `attacker`, `spam` | flags, present only when true |
| `risk_score`, `risk_level`, `risk_reasons` | risk, 0 to 100 |

`risk_level` `unknown` means the risk data was not available. It does not mean the address is clean.

The full list is at [openipdata.org/api](https://openipdata.org/api).

## Replacing GeoLite2

The files use the GeoLite2-City and GeoLite2-ASN record layouts. No account and no licence key are needed. Existing MaxMind DB readers open them. A library that insists on the exact database type name may refuse them (geoip2-golang does so for the city file).

More: [openipdata.org/geolite2-alternative](https://openipdata.org/geolite2-alternative).

## Links

- [Download the files](https://openipdata.org/download)
- [JSON API](https://openipdata.org/api)
- [GeoLite2 alternative](https://openipdata.org/geolite2-alternative)
- [MCP server for AI agents](https://openipdata.org/mcp)

## Licence

The code of this package is MIT (see `LICENSE`). The database files are dedicated to the public domain under [CC0 1.0](https://creativecommons.org/publicdomain/zero/1.0/). In the city file, the city, country and continent ids, the coordinates and the time zones come from [GeoNames](https://www.geonames.org/) (CC BY 4.0), which asks for attribution.
