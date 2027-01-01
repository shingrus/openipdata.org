# AGENTS.md

The current rules for agents working on this repo. Details, measurements, rationale and history live in [`docs/decisions/`](docs/decisions/) (one file per area, linked below). Before you change an area, read its file. When you change behaviour, update the area file (full spec, numbers) and this file only if a rule changes. Keep this file short: no measurements, no dates, no history here.

## Overview

- The goal, which every piece of work serves: the most complete and accurate free IP geolocation and IP risk data there is, the first choice of anyone who needs such data for free. Keep chasing it: judge every proposal and change by whether it brings that closer (coverage, accuracy, freshness, being found and easy to use), measure against the other free databases, and say where we stand and what the next gain is.
- This repo holds the openipdata.org data workers, workflows, builders, and the website (`site/`).
- The repo must stay self-contained: no imports, submodules, URLs, or file references to other repos. Reproduce anything needed here.
- Instructions and startup commands for the website live in `site/README.md`; for the worker in `README.md` and `infra/README.md`.

## How agents work on this repo

- Roles: the coordinating agent (the strongest model) agrees the design with the owner, writes the briefs, reviews every diff, runs the tests and checks the result itself; a faster, lower-cost subagent writes the code; a SEPARATE reviewer agent with a fresh context is used for risky changes only (anything under `infra/`, anything that touches visitor data, large changes). A fix of a few lines may be made directly. The cheapest model is for searches only.
- One working copy per session: when another session may be editing this repo, work in your own git worktree and branch. Never mix the uncommitted work of two sessions in one folder; if it happened, commit your part alone and say which files you left out. Respect pre-existing uncommitted worker changes when working on the website.
- Server setup is tested before it reaches the owner: a change under `infra/` is run once in a throwaway Ubuntu 24.04 container first (the init script as far as a container allows, `nginx -t`, `knotc conf-check`, `bash -n`, `shellcheck`). Say exactly what could not be exercised (systemd units, the firewall) and give the commands to check it on the VM.
- Follow the reference: for anything visual, or anything the owner asks to repeat from another site, read the design mockup or the reference first and copy what it does; list every difference and get the owner's yes before building it. When a request can be read two ways, ask one question first. Do not invent.
- Nothing is committed, pushed or deployed, and nothing is done on a VM, without the owner's explicit word for that change. A push to `master` that touches `hatchet/` or `mmdbbuilder/` deploys the worker; a `site-*` tag deploys the website.
- Planned, not implemented (agree details before building): `iplistener` on the web VM. Local website work must not publish or change production.

## Layout

Full module descriptions: [`docs/decisions/modules.md`](docs/decisions/modules.md).

- `hatchet/`: Go module, binary `openipdata-worker`, the Hatchet worker. `main.go` registers workflows; one folder per workflow (see the table below). Shared code: `schema/` (creates and upgrades the Postgres tables), `publish/` (R2 and GitHub releases; a file already there byte-for-byte is not sent again), `rirstats/` (RIR delegated stats, ranges to prefixes), `download/` (conditional download, the caller passes the HTTP client; `download.Capped`, `download.Within`, `download.CheckedAt`), `outputs/` (prune old output dirs, last log lines, file size, `Pace`), `ipdata/` (public-address check, country check, announced prefixes of `public.asn.json`, the `seen_at` filter). Workflows share this code, never each other's downloaded files.
- `mmdbbuilder/`: Go module, standalone CLI `mmdbbuilder` with subcommands `asn`, `geo`, `risk`, `eval`, `stamp`, `convert` (flat build output to the published GeoLite2-City / GeoLite2-ASN layouts), `lookup` and `gaps` (both read the flat and the published layout). Flags of `geo`: see the geo files below and `README.md`, "Commands".
- `site/`: Go module, binary `openipdata-site`, the website (one static binary behind nginx behind Cloudflare).
- `infra/`: worker VM provisioning, units, env template, updater. `infra/site/`: website VM setup (init script, updater, MMDB puller, Cloudflare range script, nginx and Knot files, units). No Go code.
- `iplistener/`: Go module run on the web servers that serve visitors; tails the nginx access log into `public.visitor_ips`. Must not import `hatchet` or `mmdbbuilder`.
- `beacon/`: Go module, binary `openipdata-beacon` (deps: `golang-dnstap`, `miekg/dns`, `go-redis`, `protobuf`), stores the resolver of each one-time DNS name in Redis. Must not import `hatchet`, `mmdbbuilder`, `site` or `iplistener`.
- `tools/mapdata/` (makes `site/static/world.bin` from Natural Earth), `tools/whoisdistricts/` (makes `hatchet/geofeeds/whois-districts.txt` from GeoNames): Go, standard library only, run by hand; source, licence and command in their READMEs. `tools/llm-codes-test/`: scratch Python test, not run by the worker; sends router hop name patterns only, never visitor names. `tools/geo-bench/`: bash and Python, run by hand; rebuilds a production geo build locally from the worker's packed inputs and scores variants without a layer against RIPE Atlas; inputs stay outside the repo.
- `mcp/`: `server.json` of the MCP registry listing, published by hand by the owner (`mcp/README.md`). No code.
- `packages/`: the `openipdata` client packages for npm (`packages/npm`) and PyPI (`packages/python`): download the release files, look them up, call the JSON API. Published by hand by the owner (`packages/README.md`).
- No `go.mod` or Go code at the repo root. Each module builds on its own.
- `hatchet` must not import `mmdbbuilder`; it runs the `mmdbbuilder` binary (and, for `resolve-ips`, `scamper`) found next to its own executable.

## General rules

- Use Hatchet's current terms: workflow, task, worker, run. Never "job" or "step".
- The worker has 4 slots (`hatchet.WithSlots(4)`). Every task gets its options from `taskRetry` (`hatchet/main.go`), which lets it wait up to 1 hour for a free slot (`taskQueueWait`; Hatchet's default of 5 minutes failed tasks around 00:15 UTC, when `sync-geofeeds` and other long tasks hold all slots). A new task must use `taskRetry`.
- Keep it simple: read env vars directly in `main.go`; no config packages or frameworks. Use the standard library where possible (e.g. `encoding/json`).
- Postgres is the source of truth; the VM only keeps caches and the last few builds. Exception: the ARIN records live in files on the VM with a daily copy in private R2 ([arin.md](docs/decisions/arin.md)).
- Output files (MMDB, SQLite) are rebuilt from scratch each run and written via a `.tmp` file plus rename. Exception: the light `scores_only` run of `build-asn-data` replaces only the `geo_scores` table in the newest published ASN SQLite file.
- Secrets live only in the env file. Never put secrets or visitor IPs in Hatchet task inputs, outputs, log lines, or returned errors. Outputs have counts only. Errors that could quote an IP are scrubbed (`dbError`, `scrubIPs` / `rdns.ScrubIPs`); HTTP errors that could hold a key become fixed texts.
- Pass every error from `pgx.Connect` / `ParseConfig` through `schema.HideDSN` (pgx can echo the whole `PGSQL` value). Errors about `R2` use the fixed `publish.ErrInvalidR2`.
- A loop that can run for more than a few minutes logs its progress: one line with what there is to do, then at most one line a minute (`outputs.Pace`, `outputs.ProgressEvery`), counts only.
- Every downloaded or fetched file is untrusted: size caps, line caps, strict parsing, bad rows counted by reason and never echoed, a file below its minimum is "not the file" (its saved copy removed).

### Postgres

- One writer per table; every other workflow only reads it:
  `public.asn` ← `build-asn-data`; `public.asn_geo_pdb`, `public.geo_ix_pdb` ← `sync-peeringdb`; `public.asn_domain` ← `update-asn-domains`;
  `public.geo_eval` ← `build-geo-data`; `public.geofeed_urls` ← `sync-geofeeds`;
  `public.visitor_ips` ← external websites through `iplistener` (insert, or update of `last_seen_at` only); `resolve-ips` is its only deleter (never inserts or updates);
  `public.network_traces`, `public.traced_networks`, `public.ip_ptr_names`, `public.customer_name_networks`, `public.rdns_geo_layer` ← `resolve-ips`;
  `public.rdns_city_rules`, `public.rdns_hoiho_rules`, `public.rdns_hoiho_rejected_domains`, `public.rdns_llm_answers` ← `learn-rdns-rules`;
  `public.mlab_hop_names` ← `import-mlab`; `public.tor_relays` ← `sync-tor`; `public.vpn_addresses` ← `sync-vpn`; `public.attacker_ips` ← `sync-ipsum`; `public.forum_spam_ips` ← `sync-forum-spam`; `public.open_proxy_ips` ← `sync-proxies`; `public.c2_feed_servers` ← `sync-c2-feeds`; `public.botnet_c2_servers` ← `sync-threatfox`; `public.honeypot_hits` ← `sync-honeypots`; `public.location_fixes` ← `sync-location-fixes` (`build-geo-data` only reads it, for `75-location-fixes`).
- Schema changes go in `hatchet/schema` (idempotent `IF NOT EXISTS` statements), never by hand. A workflow runs DDL only for tables it writes, through its own `schema.Ensure<X>` (never `schema.Ensure` unless it writes the ASN tables): `ALTER TABLE` takes an ACCESS EXCLUSIVE lock even when the column exists. `public.geofeed_urls` pre-dates this repo; its definition must not change.
- Do not delete rows from `public.asn`. `build-asn-data` sets `public.asn.seen_at` for every ASN in the source at least once a day (at once for an inserted or changed row); readers use it to ignore old rows (NULL = not yet seen since the column was added). `max(seen_at)` is the table's version for caches and change checks.
- `sync-peeringdb` replaces `public.asn_geo_pdb` and `public.geo_ix_pdb` in one transaction; an `asn_geo_pdb` shrink refuses the whole replace, a `geo_ix_pdb` shrink keeps only the old `geo_ix_pdb` rows. `public.asn_domain` holds the final domain per ASN (PeeringDB wins over RDAP; cleanup rules in `hatchet/domains/clean.go`).
- Readers of `public.asn.json` read only what they need in SQL (`ipdata.PrefixesJSON`) and repeat a failed jsonb cast with the whole json (`ipdata.WithJSONFallback`).

### Data between workflows

Through Postgres, except these files in the private R2 bucket (each read only by the named reader; a workflow's own caches on the VM are never read by another workflow):

| R2 key | Writer | Reader |
|---|---|---|
| `internal/layers/70-geofeeds.csv.gz`, `60-whois.csv.gz`, `37-whois-text.csv.gz`, `39-github-geofeeds.csv.gz` | `sync-geofeeds` | `build-geo-data` |
| `internal/bgp/communities.csv.gz` | `sync-bgp` | `build-geo-data` (`25-bgp`) |
| `internal/layers/36-mlab.csv.gz`, `36-same-router.csv.gz` | `import-mlab` | `build-geo-data` |
| `internal/layers/35-speedtest-site.csv.gz`, `internal/mlab/speedtest-rtt.csv.gz` | `import-mlab-sites` | `build-geo-data` |
| `internal/ping/hosting-rtt.csv.gz` | `sync-hosting-ping` | `build-geo-data` |
| `internal/layers/37-whois-arin.csv.gz`, `internal/arin/holder-cities.csv.gz` | `sync-arin-whois` | `build-geo-data` |
| `internal/risk/ip2risk.mmdb` | `build-risk-data` | the website's data puller |
| dated `<YYYY-MM-DD>/openipdata-org-ip2geo-<YYYYMMDD>.mmdb` | `build-geo-data` | `resolve-ips`, `import-mlab`, `sync-arin-whois` (own copies) |

Uploads put the sha256 in the object's user metadata; an identical object is not sent again (most layer uploads renew `LastModified` by a copy onto itself; the M-Lab site and RTT files, ping file and risk file do not). `force_upload` always sends. `build-geo-data` keeps the last download of each object with its ETag and treats an object older than its max age as missing or stale.

## Workflows

Each workflow has its own concurrency limit (the ASN writers share `asn-db`). Full specs in the linked files.

| Workflow | Schedule (UTC) | What it does | Details |
|---|---|---|---|
| `build-asn-data` | 06:03, 18:03 | ipverse asn-ip + PeeringDB + domains → `public.asn`, ip2asn MMDB, ASN SQLite; publishes; `scores_only` input refreshes only `geo_scores` | [asn.md](docs/decisions/asn.md), [publishing.md](docs/decisions/publishing.md) |
| `sync-peeringdb` | 03:23 | PeeringDB → `asn_geo_pdb`, `geo_ix_pdb` | [asn.md](docs/decisions/asn.md) |
| `update-asn-domains` | 04:11, 16:11 | domain per ASN | [asn.md](docs/decisions/asn.md) |
| `sync-geofeeds` | 00:13 | finds geofeeds (whois/IRR dumps, RDAP, domains, GitHub), checks them, uploads `70-geofeeds`, `60-whois`, `37-whois-text`, `39-github-geofeeds` | [geofeeds.md](docs/decisions/geofeeds.md) |
| `sync-bgp` | 03:41 | RIPE RIS dump → BGP community values per prefix | [geo-layers.md](docs/decisions/geo-layers.md) |
| `build-geo-data` | 07:09, 19:09 | layers (also reads `public.location_fixes`, browser reports only: `75-location-fixes`) → ip2geo MMDB, guesses, checks, evaluation, gate, publish | [geo-build.md](docs/decisions/geo-build.md) and the geo files |
| `resolve-ips` | every 30 min | traces visitor /24s, PTR names, `sample-names`, `locate` → `rdns_geo_layer` | [rdns.md](docs/decisions/rdns.md) |
| `learn-rdns-rules` | 05:17 | `learn` → `import-hoiho` → `propose-codes` (LLM) router-name city rules | [rdns-rules.md](docs/decisions/rdns-rules.md) |
| `import-mlab` | by hand | M-Lab traceroute export → `36-mlab`, `36-same-router` | [mlab.md](docs/decisions/mlab.md), [mlab-export.md](docs/mlab-export.md) |
| `import-mlab-sites` | by hand | M-Lab reply-time export → `35-speedtest-site`, RTT file | [mlab.md](docs/decisions/mlab.md), [mlab-export.md](docs/mlab-export.md) |
| `sync-hosting-ping` | 02:26 on the 1st | pings hosting /24s, well-known anycast addresses and the TLD name servers of the root zone from 27 Google Cloud regions → ping file | [hosting-ping.md](docs/decisions/hosting-ping.md) |
| `sync-arin-whois` | :19, :49 | ARIN RDAP walk of the gap → `37-whois-arin`, holder blocks | [arin.md](docs/decisions/arin.md) |
| `sync-tor`, `sync-vpn`, `sync-ipsum`, `sync-forum-spam`, `sync-proxies`, `sync-c2-feeds`, `sync-threatfox`, `sync-honeypots` | hourly to daily | risk source tables | [risk.md](docs/decisions/risk.md) |
| `sync-location-fixes` | :27 hourly | visitors' location reports (browser position, `/fix` form) from the site's Redis stream → `public.location_fixes`; `build-geo-data` reads the browser rows for `75-location-fixes` | [location-fixes.md](docs/decisions/location-fixes.md) |
| `build-risk-data` | :33 hourly | risk tables + cloud/bot/relay files → `ip2risk.mmdb` in private R2 (never a release) | [risk.md](docs/decisions/risk.md) |

Workflow-specific hard rules:

- `resolve-ips`: IPv4 global unicast only. Visitor IPs and every traced IP stay in Postgres and the batch file under `/var/lib/openipdata/rdns/`. DDL runs once per run, in `pick-networks` (`connectEnsure`); the other tasks connect without DDL. `locate` replaces `rdns_geo_layer` in one transaction and refuses a shrink of more than 10% of the sticky rows (`force_replace` overrides).
- `learn-rdns-rules`: the three tasks share the dictionary cache and must not run at the same time. `propose-codes` sends only name patterns to the LLM, never a name or an IP (a required unit test checks it); neither the Anthropic nor the OpenRouter key ever appears anywhere.
- `sync-arin-whois`: two requests a second to ARIN in all; the files are guarded by a `flock`; never restarts the walk only because R2 was down.
- `sync-geofeeds`: HTTP and FTP requests use IPv4 only and never reach non-public addresses (feed URLs come from whois records anyone can write). A problem with the whois rows only skips them, never blocks the geofeed rows. A feed found only on a domain keeps only rows inside that ASN's prefixes.
- `sync-hosting-ping`: the GCP key is a secret; every VM is labelled, self-deletes after 4 hours, and is always deleted before the task returns.

## Geo build

Details: [geo-layers.md](docs/decisions/geo-layers.md), [geo-placing.md](docs/decisions/geo-placing.md), [geo-guesses-and-checks.md](docs/decisions/geo-guesses-and-checks.md), [geo-build.md](docs/decisions/geo-build.md), [publishing.md](docs/decisions/publishing.md).

- Layers have ONE format and ONE name in every stage: a gzipped CSV in the geofeed (RFC 8805) layout, header `prefix,country,region,city,source`, named `NN-name.csv.gz`; the number is the order. `download` empties the layers dir and each source writes its file through the one shared writer. The build passes every `*.csv.gz` in the dir, sorted by name, to `mmdbbuilder geo`; there is no per-layer code. Special rules live only in `layerRules` (`geo/pipeline.go`), one line per layer; a rule between two layers (`-pockets`, `-keep-narrow`) is added in `geoArgs` next to `-kosovo`. A new layer is a new file name, not new code.
- Current layers: `10-rir`, `20-ipverse`, `25-bgp`, `30-pdb`, `35-speedtest-site`, `36-mlab`, `36-same-router`, `37-whois-arin`, `37-whois-text`, `38-asn-geofeed`, `39-github-geofeeds`, `40-hosting`, `50-ix`, `60-whois`, `65-rdns`, `67-rdns-names`, `68-cloud-regions`, `70-geofeeds`, `75-location-fixes`. `35-rdns-wide` is off (not written). `75-location-fixes` is made by `build-geo-data` itself from the browser rows of `public.location_fixes` (the nearest GeoNames place within 30 km in the visitor's `geo_country` that owns its name the way the builder places it; no VPN, Tor, relay, hosting or cloud address; `-same-country`, wins over a geofeed city of the same country; internal, never uploaded; left out of the holdout build). Optional layers that are absent are listed in `Source.SkippedLayers`; only a stale required R2 layer (`60-whois`, `70-geofeeds`, or an existing old `37-whois-text`) withholds the `HC_PING_GEO` ping.
- Row rules in the builder (every layer): a row's country must be a country today (`validCountries`); a mainland label on a territory's own city is the territory (`territoryOf`, a fixed measured table only); an AL row inside a Kosovo holder's prefix is XK (`-kosovo`, a fixed measured table); city names are cleaned before placing (with `-geonames`); a city is placed in the row's region (US states directly, other countries by region codes learned from the rows); a city the main GeoNames list lacks is placed from the full list (`-geonames-all`); an IPv4 row with only a country keeps a city another layer wrote (`keepCity`); a broader `37-whois-text` row is written around the IPv4 `30-pdb` /24 rows with a city inside it (`-pockets`); at an IPv4 address whose city is from `30-pdb` and which a `30-pdb` row with a city of /20 or longer covers (not necessarily the one that wrote it), `36-mlab` writes nothing (`-keep-narrow`).
- Guesses fill only what has a country and no city, IPv4 only, from one snapshot taken after all layers (a guess is never evidence for another guess): `81-org-city` (`-org-cities`, the PeeringDB organisation city of ISP-type networks, first), `80-asn-main` (`-asn-main`), then the `-fallback` ladder `82-asn-likely`, `84-asn-near`, `85-asn-half`, `86-country-main`, `88-asn-far`, `89-asn-anywhere`, `89-country-near`; `85-holder-city` (`-holders`) for unannounced space. Every guess source starts with 8 and is listed in `guessSources` / `isGuessSource` and `noSampleSources` (the site's `guessSources` copy must stay equal: `TestGuessSourcesMatchBuilder`).
- Speed-of-light checks: `-rtt-country` and `-ping-country` (before the guesses) may change a country; `-rtt-city` / `-ping-city` (last) replace a physically impossible non-geofeed city with `87-rtt-network` or `87-rtt-country`; `-anycast` (the very last, same file) only adds `anycast` = true (`traits.is_anycast` after `convert`) to anycast /24s, information only, never a change of country or city. `-rtt-city-move` lets the city check move a country to a clearly fitting neighbour city; `-rtt-city-feed` lets it replace a geofeed city far beyond the disks. All need `-geonames`; none runs in the holdout build or the retry without GeoNames.
- Without a new flag, the builder's output must be byte-identical to before (apart from the build epoch); every new rule says so and is checked against the old binary on real files. `hatchet/geo` parses the builder's stdout only with anchored line patterns, so new summary lines are allowed.
- Measure before building: a geo change is measured with the real builder on real layer files against RIPE Atlas (report +right / -lost probes) before it is built or pushed; the numbers go into the area file.
- `build-geo-data` publishes only the GeoLite2-City layout file `openipdata-org-ip2geo.mmdb` (R2 dated key and rolling release `latest`); `build-asn-data` publishes `openipdata-org-ip2asn.mmdb` and `asn-openipdata.sqlite3`. The flat files are internal. `evaluate` scores each build into `public.geo_eval` and stamps the scores into the MMDB metadata; `publish` refuses a clear drop against the last published row (`geo.ErrGate`). All MMDB reading is done by `mmdbbuilder`, never by `hatchet`. Published files are never sent twice (sha256 / release digest).
- Pairs kept equal by hand across modules (each has a test or a comment naming the other): `feedState` / `regionAdmin1`; the builder's and site's guess source lists; `riskBots` / bot lists; `pathKind` / `hpKind`; `isCLI` / the nginx `$openipdata_cli` map (`TestNginxClientList`); the worker's and the site's `companyGateways` (`TestCompanyGatewaysMatchWorker`); `readFixPlaces` (`hatchet/geo/locationfixes.go`) / the builder's `loadGeoNamesOpts` and `placeIn` (which place owns a name); the flag names `tor`, `vpn`, `relay`, `hosting`, `cloud`, `unknown` of the site's `fixRisk` / `fixRiskSkip` and `fixRiskUnknown` in `hatchet/geo/locationfixes.go`.

## IP risk database

Details: [risk.md](docs/decisions/risk.md).

- `ip2risk.mmdb` (`OpenIPData-Risk`) is built hourly by `build-risk-data` and put only in the PRIVATE R2 bucket, never on a release. It is for the site and the API only.
- A flag exists only when true; absence is never "clean". A flag the collector could not read is listed in the file's `skipped` metadata and shown as unknown, never as "no". Connection type, cloud provider, known bots and `network_flagged` are information only and never change the score. Weights are constants in `mmdbbuilder/risk.go`.

## Website

Details: [site.md](docs/decisions/site.md) (pages, panels, API, share, SEO, styles, honeypot), [site-server.md](docs/decisions/site-server.md) (VM, updater, data puller, nginx, beacon, build). Commands: `site/README.md`.

### Stack and dependencies

- Go only: `net/http` plus `html/template` parsed once at start. No Node, npm, client framework, CSS tool or other build step. Do not change the stack without discussing it.
- `site/` must not import `hatchet`, `mmdbbuilder` or `iplistener`. Its only third-party dependencies are the MMDB reader and `modernc.org/sqlite` (pure Go, same version as the worker's, so the binary stays a static `CGO_ENABLED=0` build). A new dependency needs the owner's OK. Templates, CSS, scripts, icons, `world.bin` and the two font files are embedded (`go:embed`).
- The site may share a VM with the worker but stays fully separate: own user, `/opt/openipdata-site`, `/var/lib/openipdata-site`, data only from the GitHub releases (and the risk file from private R2), never the worker's files. It reads no Postgres table and no status file.

### Page rules

- Pages are server-rendered and as light as possible: all CSS inlined, no images except the home-screen icon PNG and the favicon files (ICO, 192 px PNG, SVG), no map SDK (the map is server-drawn SVG). JavaScript only: `head.js`, `theme.js`, `fill.js`, `resolver.js`, `panel.js`, `share.js`, `chart.js`, `geo.js`, each only on pages that use it, inlined with a CSP hash computed at start from the exact text. Nothing may block rendering; scripts sit at the end of the body, extras are asynchronous with a timeout, and the page is complete without them. In script sources a comment is always on its own line.
- No third-party request, except Cloudflare Web Analytics on indexable pages only, when `CF_ANALYTICS_TOKEN` is valid (an invalid value logs one warning and never fails the start). No cookie, nothing stored on the device, no consent banner.
- Design "Console": dark-first panels, hairline borders, Geist and Geist Mono, one orange accent, dark and light themes. Very little text: no taglines, hints or filler. No flag emoji. Links: `a{color:inherit}` with the accent on hover; only links in `.tbl`, `.pf`, `.note`, `.head` (and `.body` of a blog post) are orange with an underline on hover (`TestLinkColourRule`).
- Unknown stays unknown: a missing value is a dash or left out, never a sample, default or "estimated" value.
- Visitor data: the visitor's own page is `private, no-store`. Addresses, report ids, beacon tokens, search terms, pasted lists and request headers are never logged. Shared reports (only when the visitor presses Share) are the only stored visitor addresses, kept 30 days in Redis. Location fixes store only the /24 (IPv6 /48) and a position rounded to about 1 km, never a full address; the browser position is read only after a click or a permission the visitor already gave ([location-fixes.md](docs/decisions/location-fixes.md)).
- Caching: ASN-type pages are `public, max-age=300`; good answers of the data pages (network, organization, prefix, rankings, countries, `prefixes.txt`, `/api/as<n>`, `/download`, `/api`, `/mcp`, bulk GET) get `edgeCache` (`s-maxage=43200`) only when complete, and so does the 404 of a network, organization, prefix, country, `prefixes.txt`, IP range or `/api/as<n>` URL, and the permanent redirects of an organization URL (a one-network organization to its network page, an older spelling of a slug to the canonical page); a lookup page `/?<ip>` is `lookupCache` (`public, max-age=300, s-maxage=3600`: the Risk data is rebuilt hourly; the Cloudflare cache rule leaves out the `isCLI` User-Agents); redirects other than the organization ones, every other 4xx, 5xx, search, `/`, `/json`, `/ip`, `/share`, `/report/`, `/resolver`, `/ss`, robots, llms, `/openapi.json` and sitemaps never get an edge cache; the default unknown-path 404 is `no-store`. Every HTML answer of the site binary also carries `no-transform` (added in one place, the handler wrapper `site/notransform.go`), so nginx compresses the pages itself.
- Every answer carries HSTS (`includeSubDomains`) and the `Permissions-Policy`. A new host under `openipdata.org` must serve HTTPS. Lookup pages, search results, error pages, reports, status, bulk results, prefixes not announced exactly and the pages of networks and organizations that announce nothing are `noindex` and have no canonical or description; `/`, the other network and organization pages, ranking, country, download, compare and blog pages are indexable.
- Style parts: a page inlines only the CSS files of the parts it shows; the choice is made in one place per page kind (`view.homeCSS()`, `renderASN`, the report handler); `TestStylePartsFollowThePage` checks it. A new panel gets its own CSS file, never rules in `style.css`.
- Reuse before adding (strict): a new element first uses classes the page already carries (`.note`, `.num`, `.mono`, `.head`, `.panel`, `.tbl`, ...); a new CSS rule, class or file is written only when no existing class gives the look, and the change says which classes were tried. Every brief to a subagent repeats this rule; the reviewer lists every new CSS rule of a diff and removes each one an existing class could replace, before any size limit is touched.
- Page budgets: `site/budget_test.go` (`TestPageBudgets`) limits size, allocations and time per page kind; `TestMapSizes` and `TestVisitorPageSize` limit the heavy pages. A limit is raised only for a change the owner agreed to, in the same commit, with the bytes and the reason on its line; first look for styles or script a page carries without using them. A new page kind gets a line there.
- No real route may look like a scanner path (`TestTrapRulesMissEveryRoute`, honeypot rules in `site/honeypot.go`).

### Settings and server

- Fixed wiring (`LISTEN`, data paths, `REAL_IP_HEADER`, `V4_URL`, `V6_URL`) is set in the unit and must NOT be put in the env file. Operator settings and secrets (`CF_ANALYTICS_TOKEN`, `SHARE`, `SITE_ORIGIN`, `MAINTENANCE_TOKEN`, `HONEYPOT`, `FIXES`, `R2_SITE`, `NTFY_URL`, ping URLs, `GITHUB_REPO`) go in the ONE env file `/etc/openipdata-site/openipdata-site.env`. Never add a separate config, key or credential file. `TEST_IP` is for local runs only (every local run or preview sets it), never on a server.
- The client address comes from `REAL_IP_HEADER` only when the connection is from loopback (nginx). A missing or invalid value is unknown, never the proxy's address.
- Deploy is blue/green by `openipdata-site-update` from the rolling release `site`, built by `.github/workflows/site.yml` on a `site-*` tag on a `master` commit. The nginx link `openipdata-site-live.conf` is the only record of the live port. A bad build never touches the live side.
- Website data files are published artifacts, never another workflow's cache directories. Keep datasets, secrets and build output out of Git. Committed exceptions: the fonts, `site/static/world.bin`, the icons, and the tiny MMDB fixtures in `site/testdata/` (commands in `site/README.md`).

## Worker VM

Details: [worker-vm.md](docs/decisions/worker-vm.md), `infra/README.md`.

- User/group `openipdata`, no login shell. Binaries `/opt/openipdata/bin/{openipdata-worker,mmdbbuilder,scamper}` (root, 0755, not setuid; `scamper` built from the pinned tarball, the unit grants only `CAP_NET_RAW`). Env file `/etc/openipdata/worker.env` (root:openipdata, 0640). State `/var/lib/openipdata` (the only writable path). Build cache `/var/cache/openipdata-build` (safe to delete). Local resolver `unbound` on `127.0.0.1:5335`, used only for the worker's PTR lookups.
- `infra/init-hatchet-runner-vm.sh` is idempotent, never overwrites the env file, and is for first setup and infra changes (scamper, unbound, units, secrets). Worker code is deployed by the updater: a push to `master` touching `hatchet/**`, `mmdbbuilder/**` or the workflow file builds both binaries into the rolling release `worker`; the timer installs them when no task runs (`worker-busy` marker) and rolls back a crash loop.
