# sync-geofeeds and data between workflows (full text)

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## From AGENTS.md

- `public.geofeed_urls` is the one list of every geofeed URL ever found (the table pre-dates this repo and its definition
  must not change). `discover` upserts into it (new URL: insert; known URL: `last_seen_at = now()` and `sources` = sorted
  distinct union, never a removed source) and never deletes rows. `check-feeds` fetches a GitHub file page (`github.com/<owner>/<repo>/blob/<ref>/<path>`, a web page) from `raw.githubusercontent.com/<owner>/<repo>/<ref>/<path>` (`feedFetchURL`; the row, the stored copy and its header keep the address as found; 2026-11-22: of the 285 `html` rows, 52 such pages were feeds with about 700 IPv4 rows no other feed had, +1 RIPE Atlas probe; Google Sheets exports and following links on pages were measured too and left out: 31 and 100 rows). `check-feeds` writes only `last_checked_at`,
  `last_success_at`, `last_fetch_status` (our status names) and `result_text` (`HTTP 200, 3412 rows`, `HTTP 404`, or a short
  error), in batches. Its backoff and the 30-day working window depend only on the timestamps (failing since
  `last_success_at`, or `first_seen_at` if it never worked), never on the status text, so rows written by an older tool
  just come due. The stored feed copies on the VM are only caches.
- Data between workflows goes through Postgres tables, except the BGP community values (`sync-bgp` -> `internal/bgp/communities.csv.gz` in the private R2 bucket, read only by `build-geo-data`), the M-Lab hop layer (`import-mlab` -> `internal/layers/36-mlab.csv.gz`, read only by `build-geo-data`), the M-Lab same-router layer (`import-mlab` -> `internal/layers/36-same-router.csv.gz`, read only by `build-geo-data`), the M-Lab site layer (`import-mlab-sites` -> `internal/layers/35-speedtest-site.csv.gz`, read only by `build-geo-data`), the M-Lab reply times (`import-mlab-sites` -> `internal/mlab/speedtest-rtt.csv.gz`, read only by `build-geo-data`, for the RTT country check), the hosting ping times (`sync-hosting-ping` -> `internal/ping/hosting-rtt.csv.gz`, read only by `build-geo-data`, for the ping country check and the ping city check), the ARIN registrant city layer (`sync-arin-whois` -> `internal/layers/37-whois-arin.csv.gz`, read only by `build-geo-data`; its own backup of the records, `internal/arin/records.csv.gz`, is read by no other workflow), the ARIN holder blocks (`sync-arin-whois` -> `internal/arin/holder-cities.csv.gz`, read only by `build-geo-data`, for the guess `85-holder-city`), the geofeed rows (millions of rows), the whois geoloc
  rows (city rows for RIPE, APNIC and AFRINIC `inetnum` objects with a `geoloc:`), the whois text rows (RIPE and AFRINIC `inetnum` text that names a city, and the `city:` line of LACNIC inetnums) and the GitHub geofeed rows (feeds found in public GitHub repositories): `sync-geofeeds` uploads them as the
  layer files `70-geofeeds.csv.gz`, `60-whois.csv.gz`, `37-whois-text.csv.gz` and `39-github-geofeeds.csv.gz`, each to the fixed key `internal/layers/<name>` in the private R2
  bucket, and `build-geo-data` reads them from there (no fallback to older keys).
  Both uploads put the file's sha256 in the object's user metadata (`X-Amz-Meta-Sha256`); when R2 already holds the same sha256 the bytes are not sent, and a server-side copy
  onto itself renews the object's `LastModified` (`refreshed` in the task output), because `build-geo-data` treats an object older than 3 days as stale. `force_upload` always sends the bytes.
  `build-geo-data` keeps the last download of each layer in its own `/var/lib/openipdata/geo/downloads/` with the object's ETag beside it (`<name>.etag`); `Stat` first, and an object
  with the saved ETag is not downloaded again (the saved copy is copied into `layers/`, which is still rebuilt each run); the age check always uses the object's `LastModified` from `Stat`.
  `sync-geofeeds` downloads GeoNames `cities1000.zip` itself (7-day age gate, own `dumps/` dir) before it reads the dumps and names the whois cities
  in `discover`; a problem with the whois rows (GeoNames, gate, upload) only skips them (the previous `60-whois` and `37-whois-text` files are
  kept and is not uploaded again) and is reported in the task output, never blocks the geofeed rows.
  A workflow's own caches and state on the VM (e.g. `/var/lib/openipdata/geofeeds/`) are never read by another workflow.
- `sync-geofeeds` HTTP and FTP requests use IPv4 only and must never reach non-public addresses (feed URLs come from
  whois records anyone can write). Nothing it builds is published. Its RDAP results live in `rdap.jsonl` on the VM,
  not in Postgres. `probe-domains` looks for feeds on the websites in `public.asn_domain` (source `domain`); its results
  live in `domains.jsonl`, and the announced prefixes of the ASNs of found domains in `domain-prefixes.csv`, so
  `export-rows` reads no ASN table. A feed that only this source found adds no whois blocks and keeps only rows
  inside those prefixes (drop reason `outside_asn`).

## From README.md

### `sync-geofeeds` (`hatchet/geofeeds/`, cron `13 0 * * *` UTC)

Finds every geofeed (RFC 8805) URL it can, checks each feed, and hands the checked rows to the
geo database build through the private R2 bucket. It also turns the `geoloc:` points of whois
inetnums, and the cities that the free text of RIPE and AFRINIC inetnums and the `city:` line of LACNIC inetnums name, into city rows for the same build. Nothing is published.

| Task | Runs after | Does |
|---|---|---|
| `rdap-lookups` | | checks the R2 settings (unless `skip_upload`), then looks up due ARIN, Brazil (registro.br) and Mexico (LACNIC) blocks over RDAP, within a budget per run; runs beside the other tasks |
| `probe-domains` | | needs `PGSQL` (and checks the R2 settings, unless `skip_upload`); reads the ASN website domains from `public.asn_domain` and probes the due ones for a geofeed at the usual paths, within a budget per run; runs beside the other tasks |
| `search-github` | | needs no database; searches public GitHub repositories whose name contains `geofeed` (GitHub API, `GITHUB_TOKEN` optional), lists the files of the new or changed ones and keeps the files that read as a geofeed in `github.json`, within a budget per run (40 repositories without a token, 1000 with one); a GitHub problem never fails it; runs beside the other tasks |
| `discover` | | needs `PGSQL`; reads the whois and IRR dumps (and builds the whois geoloc layer from their `geoloc` inetnums and the whois text layer from the text of the RIPE and AFRINIC ones and the `city:` line of the LACNIC ones), the RDAP results saved so far, the domain-found feeds in `domain-prefixes.csv`, the GitHub feeds in `github.json`, the built-in feed list (and the feed links on its pages), and CAIDA's lists; adds the URLs to `public.geofeed_urls` and writes the blocks that point to them, `out/60-whois.csv.gz` and `out/37-whois-text.csv.gz` (also checks the R2 settings first, unless `skip_upload`) |
| `check-feeds` | `discover` | needs `PGSQL`; fetches every due feed in `public.geofeed_urls`, keeps a checked copy of each working one, stores the results in the table, and writes the lists |
| `export-rows` | `check-feeds` | needs `PGSQL`; writes the rows of all working feeds (from `public.geofeed_urls`) that pass the ownership check, and uploads them as `70-geofeeds.csv.gz` to R2; also uploads `60-whois.csv.gz` and `37-whois-text.csv.gz`, and writes and uploads the rows of the feeds that only `search-github` found as `39-github-geofeeds.csv.gz` (a problem with any of these three never fails the task) |

`rdap-lookups`, `probe-domains` and `search-github` have no child task: they run at the same time as `discover` → `check-feeds` →
`export-rows` (about 40 minutes), so the rows reach R2 without waiting for the RDAP pass (up to
2 hours). `discover` uses the results already in `rdap.jsonl`, the feeds in `domain-prefixes.csv` and the files in `github.json`; what
this run finds is picked up by the next one (a domain-found feed only after the `probe-domains` run that
found it has finished; a GitHub feed after the `search-github` run that found it, and after `check-feeds` has fetched it). The run ends when all tasks have ended. `run-geofeeds` does the same.

- Whois dumps: RIPE and APNIC (`inetnum`, `inet6num`), AFRINIC, LACNIC. IRR dumps: RIPE, APNIC
  (`route`, `route6`), ARIN, LACNIC, and over FTP from RADB: RADB itself plus its copies of ALTDB,
  NTTCOM, JPIRR, TC, REACH, BELL, BBOI, CANARIE, PANIX and NESTEGG (Level3 has no reachable dump). A feed URL counts if it is in a `geofeed:` attribute or in any
  value that mentions "geofeed" (such as `remarks: Geofeed <url>`); fetching will weed out the rest.
- RDAP covers the space no public dump holds: the blocks ARIN delegates directly (networks
  reassigned inside them are not looked up), and the LACNIC blocks of Brazil
  and Mexico, whose national registries keep them. Blocks come from the RIRs' delegated stats
  files. Each run looks up the due ones (never checked first), at most 20,000 for ARIN (4 a second),
  3,000 for registro.br and 2,000 for LACNIC (1 a second). A block with a feed is checked again
  after 7 days, one without after 30, a failed lookup after 1. A 429 waits (`Retry-After`, or 15 s
  doubling up to 5 minutes) and asks again; after 5 in a row that registry stops for the run.
  So does a registry after 10 failed lookups in a row, and every registry after 2 hours: the
  rest is due next run. A failed lookup keeps the block's last answer, which counts for 45 days
  after its last good lookup; a result not looked up for 90 days is removed.
  A feed is a `Geofeed` remark or a `geo` link, like in whois.
- RDAP results are appended to `/var/lib/openipdata/geofeeds/rdap.jsonl` as they come in (a
  retried task resumes) and compacted after each run (a new file renamed over the old one).
  `discover` may read it at any time: it skips a line still being written. It is this workflow's own state: losing it
  costs a few days of lookups, while CAIDA's lists still cover ARIN. Manual runs can pass
  `{"rdap_budget": N}` (or `run-geofeeds -rdap-budget N`) to cap the lookups per registry.
- `probe-domains` finds feeds that no whois record points to, on the websites of the ASNs. Once per
  run it reads `SELECT asn, domain FROM public.asn_domain` (read only, no `schema.Ensure`; a missing
  `PGSQL` fails the task without retries) and groups the ASNs by domain (an ASN's domain is already
  a registered domain). For each domain it tries, in order, and stops at the first hit:
  `https://<domain>/geofeed.csv`, `https://geofeed.<domain>/geofeed.csv`,
  `https://www.<domain>/geofeed.csv`, `https://<domain>/.well-known/geofeed.csv`. A hit is HTTP 200,
  a body that is not HTML, and at least one valid row (the geofeed row check below) among the first 50
  data lines; at most 1 MB is read per request. Requests use the same IPv4-only, public-address-only
  client as the feed checks, 15 s timeout, 8 domains at a time, one request at a time per domain; when
  a host gives no HTTP response, the domain's other URLs on that host are skipped.
  A domain is `found`, `none` (every host answered, or does not exist, or refused the connection, and
  none had a feed) or `failed` (a timeout, 429 or 5xx, anything that says nothing about the site).
  Found is checked again after 7 days, none after 30, failed after 1; a failed recheck keeps the last
  feed, which counts for 45 days after its last good probe. Each run probes at most 5,000 domains
  (never probed first, then the most overdue); manual runs can pass `{"domain_budget": N}` (or
  `run-geofeeds -domain-budget N`). The run stops starting domains after 2 hours.
  A line per probed domain is appended to `/var/lib/openipdata/geofeeds/domains.jsonl`
  (`domain,asns,checked,next,ok,status,url`) and flushed at once, so a retried task resumes; the file is
  compacted at the end, which also forgets domains that left `public.asn_domain`. A progress line comes
  every 5 minutes, and a summary at the end.
- At the end of the run, `probe-domains` reads `public.asn.json` for the ASNs of the domains that have a
  feed (not for all ASNs: that keeps the database egress small; ASNs not seen by `build-asn-data` for
  7 days are left out) and replaces `domain-prefixes.csv` (`url,prefix`) with their announced prefixes.
  `export-rows` reads that file and queries no ASN table.
- `discover` adds each URL in `domain-prefixes.csv` (not `domains.jsonl`, which `probe-domains` appends to
  while the other tasks run) with source `domain`, and no whois blocks. A found feed therefore reaches the
  rows after the `probe-domains` run that found it has finished, usually the next `sync-geofeeds` run. The ownership check
  works exactly as for every other feed. A feed whose only source is `domain` keeps just the rows inside
  the announced prefixes of its domain's ASNs; the other rows are dropped and counted as `outside_asn`
  (a feed with no prefixes on record loses all its rows). A feed with another source (whois, RDAP,
  IRR, list, CAIDA) is exported as before.
- `hatchet/geofeeds/feeds.txt` lists operator feeds that no whois record points to (source `list`). A `page <url>` line names an
  HTML page (Microsoft's download page) whose `.csv` links `discover` reads on each run; a page that fails or has no links is
  reported in the `list` source's `error` and does not fail the run.
- CAIDA's lists (union of the last 7 days) add ARIN and NIR feeds, which have no public dumps.
  Their use is governed by the CAIDA AUA for public datasets: publications must cite
  "The CAIDA UCSD Geofeed WHOIS dataset", https://catalog.caida.org/dataset/geofeed_whois.
- Dumps are cached in `/var/lib/openipdata/geofeeds/dumps/` and downloaded again only when the
  server's `Last-Modified` changes. A failed download falls back to the cached copy. If a whois
  dump can be read neither way, `discover` fails and the previous outputs stay: without a
  registry's blocks, its space would pass the ownership check unchecked. A missing IRR dump is
  only reported.
- `discover` adds every URL it finds to `public.geofeed_urls`, the one list of every geofeed URL ever
  found (written only by `sync-geofeeds`; the table already existed, made by an older tool, and
  `schema.EnsureGeofeedURLs` creates it only on a fresh database). A new URL is inserted with its sources;
  a known one gets `last_seen_at = now()` and its `sources` become the sorted distinct union of the old and new
  ones (a source is never removed). Rows are never deleted. Source labels: `ripe`, `apnic`, `afrinic`,
  `lacnic` (whois dumps), `irr` (all IRR dumps), `arin`, `registro.br` and `lacnic-mx` (RDAP), `domain`, `list` and `caida`.
  Written again each run, replaced via a `.tmp` file: `/var/lib/openipdata/geofeeds/blocks.csv`
  (`source,prefix,url`). IRR rows have source `irr`: route objects show who announces
  a prefix, not who holds it.
- Feeds are fetched 16 at a time, at most 2 per host, with a 3-minute limit and 256 MB cap each.
  Requests use IPv4 only (on the VM, IPv6 egress stalls for many hosts) and never reach a
  non-public address, since anyone can put a URL in a whois record. After 5 fetches in a row
  that cannot reach a host, its other feeds wait for the next run with status `host_down`,
  which counts as a failure for backoff and for dropping the stored copy.
- A feed works if it has at least one valid row: a prefix (or single address) no broader than
  /8 or /16 and not private or reserved (including shared `100.64.0.0/10` and documentation
  ranges), and an ISO 3166-1 country. A malformed region is dropped
  from the row, and a line over 64 KB is rejected. Web pages, empty files, and files with no
  valid row do not count.
- Each working feed's valid rows are kept in `/var/lib/openipdata/geofeeds/feeds/`, with its
  ETag and Last-Modified in the first line, so the next run asks for changes only. A feed that
  cannot be fetched keeps its copy for 30 days; one that answers with something else loses it
  at once. The copies are caches: the table is the record.
- A dump that cannot be read to its end adds nothing. A local file error (such as a full disk)
  fails the task instead of counting against the feeds.
- `check-feeds` fetches a GitHub file page (`github.com/<owner>/<repo>/blob/<ref>/<path>`, which answers a web page) from
  `raw.githubusercontent.com/<owner>/<repo>/<ref>/<path>` instead; the row keeps the address as found.
- `check-feeds` reads every row of `public.geofeed_urls` and writes back, every 200 feeds (a retried task
  skips feeds checked in the last hour), `last_checked_at`, `last_success_at`, `last_fetch_status` and
  `result_text`. The status is one of ours (`ok`, `http_error`, `timeout`, `host_down`, ...);
  `result_text` is `HTTP 200, 3412 rows` for a working feed (`HTTP 304, ...` when the stored copy
  was still current), `HTTP 404` for another answer, `HTTP 200, web page` (or `no data lines`, `no valid rows`,
  `over 256 MB`) for something that is not a feed, and the cut-short error for no answer (`host_down`:
  `not fetched: ...`). Failing feeds are retried every run for 3 days, then weekly, then monthly after
  60 days; a feed counts as failing since its `last_success_at` (its `first_seen_at` if it never worked).
  Only the timestamps decide, never the status text: rows from the older tool, with other statuses and old
  times, come due and are overwritten. A feed works while its last success is at most 30 days old.
- Lists in `/var/lib/openipdata/geofeeds/out/`, replaced each run:
  - `geofeeds-openipdata.txt`: URLs that worked in the last 30 days, one per line
  - `geofeeds-openipdata.csv`: every URL with `sources,status,result,last_ok` (`result` is `result_text`)
- Ownership check: a row is dropped only if the most specific whois block covering it links
  feeds on other sites only. Operators link their feed from a few whois records but describe all
  their space in it, so rows outside every block stay. A site is the registered domain of the
  feed's host (`api.cloudflare.com` and `www.cloudflare.com` are one owner), except on shared
  hosts, listed in `export.go`: there it is the first path segment (a GitHub user, an S3 or GCS
  bucket) or, on feed hosting services such as `geofeed.info`, the file itself.
- A row must be public space: an IPv6 prefix outside `2000::/3`, or inside a reserved range
  (`2001::/23` with Teredo, the documentation ranges `2001:db8::/32` and `3fff::/20`, and 6to4
  `2002::/16`), is rejected as reserved. A city over 100 bytes, or with control characters or markup, is
  dropped from the row (`bad_city`).
- A row broader than another owner's block (a /16 over their /24) is kept and counted as
  `broad_rows`: in the MMDB, that owner's more specific rows win where they exist.
- A stored feed copy that cannot be read is skipped (`unreadable_feeds`); the next check
  rewrites it.
- `export-rows` reads each stored feed twice (a check, then the data). Rows a whois block backs
  go to a temporary file and are copied after the others.
- `export-rows` writes `/var/lib/openipdata/geofeeds/out/70-geofeeds.csv.gz` and uploads it to the
  **private** R2 bucket at the fixed key `internal/layers/70-geofeeds.csv.gz`, replacing the last upload.
  It is a layer file of `build-geo-data` (see there): gzipped, in the geofeed (RFC 8805) layout with the
  header `prefix,country,region,city,source`, where `source` is the feed URL. `build-geo-data`
  reads it from there. An upload with 10% fewer rows than the last one (or under 1,000,000 on the
  first upload) is refused without retries, as is a damaged `upload.json`. After checking that a
  drop is real, a manual run with `{"force_upload": true}` (or `run-geofeeds -force-upload`)
  uploads anyway and resets the baseline. Manual runs can pass `{"skip_upload": true}` (or
  `run-geofeeds -skip-upload`) to write the file without uploading it.
  Feeds in `countryOnlyFeeds` (`export.go`; now the Sonic feeds `https://whois.sonic.net/geofeeds/`, which put whole regions in one city) keep only the country, region and city dropped (`country_only_rows` in the output); `38-asn-geofeed` follows because it is derived from these rows. Measured on the 7 Dec 2026 layers: +12 right / -0 lost Atlas probes.
- Whois geoloc layer (`60-whois.csv.gz`, one of the layers of `build-geo-data`). While `discover` reads the
  RIPE `inetnum`, APNIC `inetnum` and AFRINIC dumps (not LACNIC, not IRR, not `inet6num`), it also collects
  every IPv4 `inetnum` with a `geoloc: <lat> <lon>` whose first two fields are a latitude in [-90, 90]
  and a longitude in [-180, 180] (0 0 is skipped). After the dumps are read, `discover` drops blocks
  with more than 65,536 addresses (`too_large`) and blocks whose `country:` is not a real country, which
  includes `EU`, `ZZ`, `AP` and none (`bad_country`); names the city as the most populous GeoNames place of
  that country within 25 km of the point (the GeoNames `name`; places that are a section of a populated place
  or no longer exist are not used; no such place: `no_place`); and writes
  `/var/lib/openipdata/geofeeds/out/60-whois.csv.gz` (via a `.tmp` file) in the same format as the geofeed rows:
  region empty, `source` `whois:<registry>`, one row per CIDR prefix of the block; nested blocks are kept,
  the more specific prefix wins in the build. A GeoNames problem (not downloadable with no earlier copy) or
  no row at all never fails `discover` or touches the geofeed rows: the previous file is kept and the reason is
  in the task output (`whois.skipped`), with the blocks with a geoloc, the dropped blocks by reason, and the
  rows written. `export-rows` uploads the file to the private R2 key `internal/layers/60-whois.csv.gz`, only
  if `discover` rewrote it since the last upload (a kept old file is not sent again: its new upload time
  would hide that `discover` could not build it). The gate is the geofeed rows': more than 10% fewer rows than
  the last upload (`whois-upload.json`), or fewer than 20,000 rows on the first upload, is refused;
  `force_upload` skips it. A refusal or any other problem with this upload is a warning, not a failure: the
  reason is in the task output (`whois.skipped`) and the geofeed rows are not affected.
- Whois text layer (`37-whois-text.csv.gz`, one of the layers of `build-geo-data`). Many RIPE and AFRINIC `inetnum` objects name a
  city in their free text, and every LACNIC one has a `city:` line. While `discover` reads the RIPE `inetnum` dump, the AFRINIC dump and the LACNIC dump (AFRINIC is on as a live
  test since 2026-11-17: measured on only 25 RIPE Atlas probes, right for 68%, +5 right and -3 lost; APNIC is off: on 325
  probes it changed nothing, +54 right and -52 lost; LACNIC is on since 2026-11-17 for the `city:` line its dump has on every inetnum (the holder's city; the dump has no free text and writes an inetnum as a prefix, also a short one like `192.0.2/24`): a `city:` value that is in whole the name of a place of the country names it, also when the name is on the ignore list (`Panama` in Panama is the city; `fieldCity`), otherwise the value is matched like a text line; measured with a real rebuild on RIPE Atlas: 468,740 rows, right for 60% of the 324 probes it answers, +75 right and -33 lost; `whoisTextDumps` in `hatchet/geofeeds/whoistext.go` is the one place
  to switch a registry on or off), it matches
  the text of every IPv4 `inetnum` against the GeoNames places of the object's own country, so the 4.1 million objects
  are never kept; only a compact block (range, country, place) is kept for an object with a city. GeoNames is therefore
  loaded before the dumps are read (the same `cities1000` read as for the geoloc layer, one pass). Rules:
  - the country is the first `country:` value, upper case and cut at the first space, tab or `#` (`NL # moved` is `NL`; the
    geoloc layer reads it the same way, `whoisCountry`); one that is not a real country is dropped (`bad_country`), and so is
    a block broader than a /16 (`too_large`; measured, such records are right only 32% of the time);
  - the text is every `descr:` value, the `netname:` value and every `city:` value (only LACNIC has that one). A line is lower-cased, accents are folded, every
    character that is not a Latin letter separates words, `st` is `saint` and `ste` is `sainte`; a line with a letter
    of another script is skipped, and a Latin letter the fold table lacks (a Vietnamese vowel) only drops its own word;
    a value that is not valid UTF-8 is read as Latin-1;
  - a word group of 1 to 3 words within one line is a candidate when it is the normalised name of a GeoNames place of the
    country (main name or asciiname, and for a place of at least 15,000 people also any alternate name written in Latin letters: the alternate names of a village are mostly old or foreign spellings that an ISP or a product also carries; with several places the most populous,
    then the smaller name). The longest group wins, then the more populous place, then the smaller name: one city per
    object, written with the place's main name;
  - never a city: a group on the ignore list `hatchet/geofeeds/whois-ignore.txt` (country and region names and words
    that are also the name of some town but in a network description almost never mean that town; to stop a wrong city, add the
    word on its own line, with `#` for comments, entries may have several words; a test checks every entry survives
    normalisation), a lone `saint` or `sainte`, a single word of 3 letters or fewer, a group of words that all have 2
    letters or fewer.
  The file has one row per CIDR prefix of each block, region empty, `source` `whois-text:<registry>` (`ripe`, `afrinic` or `lacnic`), sorted by start address
  (the broader block first); nested blocks are kept, the builder inserts the broader ones first, so the narrower one
  overrides its parent. It is written through a `.tmp` file; no rows, or a GeoNames problem (the two whois layers are then both
  skipped), keeps the previous file. The task output (`whois_text`) has the objects read, the blocks with a city, the dropped
  objects by reason, the rows, bytes, the GeoNames status and `skipped`; never a name, an address or a prefix. `export-rows`
  uploads the file to `internal/layers/37-whois-text.csv.gz` (`whois_text` in its output) with the same gate as the geoloc
  file (not rebuilt since the last upload, more than 10% fewer rows than the last one in `whois-text-upload.json`, or
  fewer than 200,000 rows on the first upload, is refused; `force_upload` skips it; the rows of all registries are counted
  together and the LACNIC rows are about a quarter of the file, so a registry whose rows vanish holds the whole file back). Measured on RIPE Atlas (build of
  2026-11-16, real rebuild), the layer above the weak layers gave +384 right and -81 lost probes (net +303; right city
  54.8% to 57.0%, precision of all answers 56.6% to 58.7%); the layer's own city was right for 68% of the 995 probes it answers.
- GitHub feeds (`search-github`, `39-github-geofeeds.csv.gz`, one of the layers of `build-geo-data`). Operators also publish geofeed files in
  public GitHub repositories that no whois record links. `search-github` searches `GET /search/repositories?q=geofeed+in:name` (sorted
  by update, 100 a page, at most 10 pages, 7 s between requests, 2 s with `GITHUB_TOKEN`), keeps a repository only when its `full_name`
  is a plain `owner/repo`, it is not a fork, private, disabled or empty, the repository part contains `geofeed`, the default branch is a
  plain name and the name does not look like a test or a blacklist (counted as `skipped_names` and `skipped_other`). A new repository, or one whose
  `pushed_at` or default branch changed, is listed (`git/trees/<branch>?recursive=1`; at most 40 a run without a token, 1000 with one, then
  `stopped: budget`, or `stopped: time` after 45 minutes, and the rest waits for the next run; never-tried repositories go first, then never-listed ones whose last try failed (oldest failure first, `failed_at`), then the changed ones, the one listed longest ago first, so daily pushers cannot starve the rest). A search answer with `incomplete_results` removes nothing in that run. A tree that is truncated or larger than the read limit is still listed and counted in `incomplete`. A 401 for the token drops it for the rest of the run (`token_rejected`; the anonymous wait and budget apply). Candidates are `.csv`, `.txt` and extension-less files of 20 bytes to 32 MB that are
  not a readme, licence or RFC text and not in a test, vendor or example directory (geo/feed names first, at most 8 per repository); each is
  fetched from `raw.githubusercontent.com` and kept when the feed parser finds a valid row in at least half of its data lines. The state is
  `github.json` (per repository: `pushed_at`, branch, `listed_at`, `seen_at`, accepted paths); a repository the search stops returning stays
  30 days. A transport error or a 5xx leaves a repository for the next run; a rate limit (a 429, or a 403 with a `Retry-After` header or `X-RateLimit-Remaining: 0`; a 429 from the raw host too, leaving that repository unlisted) ends the run (`stopped:
  rate limited`) with the progress saved, while any other 403 or 451 on a tree (a blocked repository) lists it with no files and the run goes on; a failing first search page changes nothing. The token goes only to the API, never to the raw
  host, and never into a log, output or error. `discover` adds each file URL with the source `github` and no block. `export-rows` keeps
  feeds whose sources are exactly `github` out of `70-geofeeds.csv.gz` and its counts and gate, and writes their rows (same ownership
  check; rows with no city are dropped and counted as `no_city`, because the layer is `-same-country` and only adds cities) to `out/39-github-geofeeds.csv.gz`, uploaded to `internal/layers/39-github-geofeeds.csv.gz` (`github` in its output; own state file
  `github-upload.json`; no first-upload minimum and no drop limit, since three feeds carry almost all of its rows and one moving to `70-geofeeds` is normal; a problem never fails the task). A github-only feed is skipped as a duplicate when
  a feed of `public.geofeed_urls` that is not github-only and was just read is in the same GitHub repository (a dead URL does not count) or has the same stored rows, and nothing is written for a row with no city or one broader than a /16 (IPv4) or a /32 (IPv6; `too_broad`). Only feeds whose stored copy was just read count for the same-repository rule. Without a github-only feed the file is removed and nothing is uploaded; the R2 object then stays and `build-geo-data` keeps using it until it is 14 days old.
  Records broader than a /16 were right 32% of the time and are left out. The LACNIC rows (468,740, measured 2026-11-17 on top of that)
  gave +75 right and -33 lost probes (net +42) and were right for 60% of the 324 probes they answer; a `city:` value of 3 letters or
  fewer is not read (mostly abbreviations such as `MVD` or `SJO`).
  Atlas probes are mostly in the RIPE region, so the worldwide gain is smaller.
- GeoNames `cities1000.zip` (places with 1,000 or more people, CC BY) is downloaded by `discover` itself
  into `/var/lib/openipdata/geofeeds/dumps/`, with the shared conditional download. GeoNames rebuilds the file
  daily, so a copy younger than 7 days is used without contacting the server; an older one is refreshed, and
  if that fails the existing copy is used, however old, with a warning. With no copy at all neither whois layer is built.
- Deploy note: the layers moved from `internal/geofeeds/` to `internal/layers/` and `build-geo-data` has no
  fallback to the old keys. After deploying, run `sync-geofeeds` once by hand before the next `build-geo-data`
  run, or its `download` task fails on the missing `70-geofeeds.csv.gz`.
- One Postgres table written, `public.geofeed_urls` (`probe-domains` only reads two others). Dumps and feeds are streamed, never held whole in memory; local full runs
  peaked at 240–360 MB, took about 5–10 minutes, kept about 240 MB of checked feeds on disk,
  and exported about 6.4 million rows (36 MB gzipped).
