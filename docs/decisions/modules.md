# Modules and layout (full text)

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## Overview and layout (from AGENTS.md)

- This repo holds the openipdata.org data workers, workflows, builders, and the website service in `site/`.
- Workflows are being moved here from another repo step by step. This repo must stay self-contained: no imports, submodules, URLs, or file references to other repos. Reproduce anything needed here.
- `site/`: standalone Go module (`package main`, binary `openipdata-site`): the openipdata.org website, one static binary behind nginx behind Cloudflare. It may share the worker VM (decided 2026-11-14), but stays fully separate: its own user, `/opt/openipdata-site`, `/var/lib/openipdata-site`, and its data only from the GitHub releases, never the worker's files under `/var/lib/openipdata`. It must not import `hatchet`, `mmdbbuilder` or `iplistener`; its only third-party dependencies are the MMDB reader and the SQLite driver `modernc.org/sqlite` (pure Go, the same version as the worker's, so the binary stays a static `CGO_ENABLED=0` build; a new dependency needs the owner's OK). Templates, CSS and the two font files are embedded (`go:embed`).
- `infra/`: VM provisioning (`init-hatchet-runner-vm.sh`), systemd unit, env template. No Go code. `infra/site/` holds the website VM setup (init script, updater, MMDB puller, Cloudflare range script, nginx files, systemd units; no Go code).
- `hatchet/`: Go module for `openipdata-worker`, the Hatchet worker. `main.go` registers workflows; each workflow lives in its own folder (`hatchet/asn/` for `build-asn-data`, `hatchet/pdb/` for `sync-peeringdb`, `hatchet/domains/` for `update-asn-domains`, `hatchet/geofeeds/` for `sync-geofeeds`, `hatchet/bgp/` for `sync-bgp`, `hatchet/geo/` for `build-geo-data`, `hatchet/rdns/` for `resolve-ips`, `hatchet/rdnsrules/` for `learn-rdns-rules` with its tasks `learn` and `propose-codes`, `hatchet/mlab/` for `import-mlab` and `import-mlab-sites`, `hatchet/arin/` for `sync-arin-whois`, `hatchet/tor/` for `sync-tor`, `hatchet/vpn/` for `sync-vpn`, `hatchet/ipsum/` for `sync-ipsum`, `hatchet/proxies/` for `sync-proxies`, `hatchet/c2feeds/` for `sync-c2-feeds`, `hatchet/risk/` for `build-risk-data`, `hatchet/ping/` for `sync-hosting-ping`, `hatchet/threatfox/` for `sync-threatfox`, `hatchet/honeypot/` for `sync-honeypots`). `hatchet/schema/` creates and upgrades the shared Postgres tables; `hatchet/publish/` uploads artifacts to R2 and GitHub releases (a file that is already there byte-for-byte is not sent again) and downloads the R2 layer files; `hatchet/rirstats/` parses RIR delegated-extended stats and splits address ranges into prefixes; `hatchet/download/` downloads a file unless the local copy is current (the caller passes the HTTP client); `hatchet/outputs/` prunes old output directories and has the small helpers `asn` and `geo` share (last log lines, file size); `hatchet/ipdata/` has what several workflows need about IP space and `public.asn` (public-address check, country-code check, announced prefixes of `public.asn.json`, the `seen_at` filter). Workflows share this code, never each other's downloaded files.
- `mmdbbuilder/`: Go module for `mmdbbuilder`, a standalone CLI (`package main`) with one subcommand per database (`asn`, `geo`, `risk`), plus `eval` (scores a geo MMDB), `convert` (turns the finished flat geo MMDB into `openipdata-org-ip2geo.mmdb`, the MaxMind GeoLite2-City record layout; `-db`, `-out`, optional `-geonames` with `-geonames-all`; it decides by the input's `database_type`: `ip2geo` gives that file, `ip2asn` gives `openipdata-org-ip2asn.mmdb` in the GeoLite2-ASN layout, `-geonames` is then an error, any other type an error), `lookup` (reads one, in either layout (decided by the file's `database_type` once per run: `ip2geo` = the flat build output, a type containing `City` = the GeoLite2-City layout `country.iso_code`, `city.names.en`, top-level `city_source`, any other type an error; the output is byte-identical for the same data in both): a report, or with `-in`/`-out` the city of each IP of a file; a guess city is left out; `-with-source` adds a fourth column, the record's `city_source`, and `-countries` with it also writes IPs that have a country but no city, with an empty city; without the flags the output is byte-identical to before) and `gaps` (the same two layouts; the IPv4 /24s of a geo MMDB with a country and no city (a city whose `city_source` is one of the twelve guesses (`81-org-city`, `80-asn-main`, `82-asn-likely`, `84-asn-near`, `85-asn-half`, `85-holder-city`, `86-country-main`, `87-rtt-network`, `87-rtt-country`, `88-asn-far`, `89-asn-anywhere`, `89-country-near`), `25-bgp`, `30-pdb`, `35-rdns-wide`, `35-speedtest-site`, `36-mlab`, `36-same-router`, `37-whois-arin`, `37-whois-text` or `39-github-geofeeds` counts as none, so `sample-names` keeps sampling customer names there (right 82% of the time against 68% for the whois text); the list is `noSampleSources` next to `isGuessSource` and `guessSources`; `30-pdb` (about 51% right) and `35-rdns-wide` (about 36%) were added 2026-11-21 so that sampling reaches AT&T and Orange, whose customer names carry a place code (measured on RIPE Atlas: AT&T +45 / -13, Orange +32 / -4 probes once named); on the published file of 2026-11-21 the gap list grows from 10.59M to 12.55M /24s, so the sampling and ARIN walk cycles take longer), as runs `<first /24> <count> <country>`; a /24 split between countries, or with a city in any part, is left out). `geo -asn-main <asn-prefixes.csv.gz>` adds the guessed ASN main city fill after all layers, `geo -fallback` six more guesses after it, and `geo -holders <holder-cities.csv.gz>` one for address space no network announces (see the ASN main city fill, the fallback guesses and the holder city guess rules), and `geo -rtt-country <speedtest-rtt.csv.gz>` (with `-geonames`) a speed-of-light check of the country before the guesses (see the RTT country check rule), and `geo -rtt-city <speedtest-rtt.csv.gz>` (with `-geonames`) a speed-of-light check of cities after the guesses (see the RTT city check rule), and `geo -ping-country <hosting-rtt.csv.gz>` (with `-geonames`) a speed-of-light check of the country from cloud ping times, right after `-rtt-country` (see the ping country check rule), and `geo -ping-city <hosting-rtt.csv.gz>` (with `-geonames`) the same ping times as more disks for the city check (see the ping city check rule), and `geo -geonames-all <allCountries.zip|txt>` (with `-geonames`) looks the city names the main list does not place up in the full GeoNames list (see the full list rule).
- `packages/`: the client packages, both named `openipdata`: `packages/npm` (Node, ESM, one dependency `maxmind`) and `packages/python` (dependency `maxminddb`). Each downloads the two MMDBs of the release `latest` into a per-user cache and checks them against the sha256 digests of the GitHub API, looks addresses up in them, and calls `/json`. Not part of any build or CI; the owner publishes them by hand (`packages/README.md`). Their test fixtures are copies of two files of `site/testdata/`.
- `tools/llm-codes-test/`: scratch Python test (standard library only), not run by the worker: compares LLMs (through OpenRouter, key only in `OPENROUTER_TEST_API_KEY`) on proposing city codes for router-name domains. It sends router hop names only, never visitor names; its exports and answers are git-ignored.
- `tools/geo-bench/`: bash and Python (standard library only), run by hand, not by the worker: `pack.sh` packs the inputs of the newest `build-geo-data` run on the worker VM, `build.sh` rebuilds it locally with `mmdbbuilder` and scores variants without a layer or a guess input against RIPE Atlas, `compare.py` counts the probes each variant wins and loses. Inputs and outputs stay outside the repo ([README](../../tools/geo-bench/README.md)).
- `tools/mapdata/`: standalone Go module (`package main`, standard library only, run by hand, not by the worker or the site build): turns the Natural Earth 1:50m country outlines (public domain GeoJSON, not in Git) into `site/static/world.bin`, the file the website draws its map from. Source, licence, input hash and the command are in `tools/mapdata/README.md`.
- `tools/whoisdistricts/`: standalone Go module (`package main`, standard library only, run by hand, not by the worker): makes `hatchet/geofeeds/whois-districts.txt` (4,935 lines of `CC<TAB>name`, 68 KB, committed) from GeoNames `allCountries` and `cities1000` (CC BY 4.0, not in Git): names of city districts (PPLX within 30 km of a place of 100,000 people or more) that clash with a small place of the country. Source, licence and the command are in `tools/whoisdistricts/README.md`.
- `iplistener/`: standalone Go module (`package main`) plus install script, unit and env template; it runs on the web servers that serve visitors, not on the worker VM. It tails the nginx access log and upserts visitor IPs into `public.visitor_ips`. It must not import `hatchet` or `mmdbbuilder`; it reproduces small helpers (e.g. hiding the DSN in pgx errors).
- `beacon/`: standalone Go module (`package main`, binary `openipdata-beacon`, dependencies: `golang-dnstap`, `miekg/dns`, `go-redis`, `protobuf`) for the web VM. Knot DNS serves the zone `r.openipdata.org` and sends each query through dnstap to a unix socket; the daemon stores the address of the resolver that asked for `<32 hex>.r.openipdata.org` in Redis (contract in the "Server" bullet). It must not import `hatchet`, `mmdbbuilder`, `site` or `iplistener`.
- No `go.mod` or Go code at the repo root. Each module builds on its own.
- `hatchet` must not import `mmdbbuilder`; it runs the `mmdbbuilder` binary (and, for `resolve-ips`, `scamper`) found next to its own executable.

## From README.md

Workers, workflows, builders, and the website for openipdata.org.

The website lives in [`site/`](site/README.md). It is a Go module (`openipdata-site`):
one static Go binary that renders pages with `html/template`, served behind nginx and
Cloudflare. For now it serves the home page with the Accuracy panel, read from the
scores stamped into the ip2geo MMDB's metadata. Deployment and the data puller are
not implemented yet. It builds on its own, like the other Go modules.

A Go [Hatchet](https://hatchet.run) worker runs the workflows on a VM.
Hatchet Cloud keeps the schedules, run history, and dashboard; the VM runs the tasks.

The published data files are CC0 (see [`LICENSE-DATA`](LICENSE-DATA)); the code is MIT ([`LICENSE`](LICENSE)).

### Layout

| Path | Purpose |
|---|---|
| `site/` | `openipdata-site`: Go website binary (`html/template`), home page with the Accuracy panel |
| `docs/pipeline.md` | the whole pipeline on one page: workflows, data sources, tables, layers |
| `infra/` | VM provisioning script, systemd unit, env template; `infra/site/` website VM setup |
| `hatchet/` | `openipdata-worker`: the Hatchet worker; one folder per workflow |
| `iplistener/` | `iplistener`: runs on web servers, tails the nginx log into `public.visitor_ips` ([README](iplistener/README.md)) |
| `mmdbbuilder/` | `mmdbbuilder`: standalone MMDB build tool |
| `tools/geo-bench/` | local rebuild of the geo database, variants scored against RIPE Atlas ([README](../../tools/geo-bench/README.md)) |
| `tools/llm-codes-test/` | scratch LLM comparison for rDNS city codes, with results ([README](tools/llm-codes-test/README.md)) |

Shared code in `hatchet/`: `schema/` (Postgres tables), `publish/` (R2 and GitHub
releases), `rirstats/` (RIR delegated-extended stats parsing, address range to
prefixes), `download/` (conditional HTTP download) and `outputs/` (pruning old output
directories, last log lines, file size). `sync-hosting-ping` (`hatchet/ping/`) pings the hosting networks from Google Cloud once a month. `sync-geofeeds`, `sync-bgp`, `import-mlab`, `import-mlab-sites`, `sync-arin-whois` and
`build-geo-data` share `rirstats` and `download` but keep their own downloaded files.

`hatchet/` and `mmdbbuilder/` are separate Go modules and build separately.
The worker runs `mmdbbuilder` as an external binary; it does not import it.
The repo root has no Go code.

### Worker deploy

A push to `master` that changes `hatchet/` or `mmdbbuilder/` is tested and built by GitHub
(`.github/workflows/worker.yml`), which publishes `openipdata-worker`, `mmdbbuilder` and a
checksum manifest to the rolling release `worker`. A timer on the worker VM checks the release every
2 minutes, installs a new build when no task is running and puts the old one back if the worker
does not stay up. Details and rollback: [`infra/README.md`](infra/README.md).
