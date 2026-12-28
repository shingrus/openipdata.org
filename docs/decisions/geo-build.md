# build-geo-data: build, evaluation and publish gate (full text)

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## From README.md

### `build-geo-data` (`hatchet/geo/`, cron `9 7,19 * * *` UTC)

Builds the ip2geo MMDB (country and city per prefix) in layers; each layer replaces what the
layers before it put under its prefixes. This is the flat build output (internal; `publish` converts it, see below). A flat record has `country_code`, `country_name`, `city_name` and,
when it has a city, `city_source`: the name of the layer file without `.csv.gz` (e.g. `70-geofeeds`) that wrote
the city (a record without a city has none). When the build has GeoNames, a record whose city GeoNames
places (country + name, the most populous place on a clash) also has `latitude` and
`longitude`, doubles rounded to 4 decimals; a city that is not placed and a record without a city have neither.
A US row whose `region` column is `US-XX` (or a bare `XX`) is placed in that state when GeoNames has a place of
that name in it and it is not the place the name alone gives (`Portland` with `US-ME` is Portland, Maine, not
Oregon); such a record also has `city_region`, the GeoNames admin1 code, and no other record has that key. The
guesses and the RTT city check carry the region with the city, and `convert` finds the id and time zone of the
regional place; the published layout has no new key. A region of any other country is not used (its ISO 3166-2 code
is not the GeoNames admin1 code). On the build of 2026-11-25 this placed 245,342 layer rows by their region and gave
+59 right and 0 lost RIPE Atlas probes (right city 61.57% -> 62.00%). `geo` prints
`city-regions: R rows placed by their region`.
`eval` scores our cities per `city_source`; it places a city by the record's own `latitude` and `longitude` when it
has them, else by name.

After all layers, `mmdbbuilder geo -asn-main` adds one guessed fill, `80-asn-main` (it is not a layer file: it needs the
merged result). For each ASN and country, the addresses that already have a city are counted per city. When one city has at
least 90% of them and there are at least 256 such addresses (with GeoNames, only cities it places are counted; others are ignored for the counts and never overwritten; and a city is then the place GeoNames gives it, so two spellings or names of one place, `São Paulo` and `Sao Paulo`, count together, for this guess and for the fallback guesses), the ASN's addresses in that country that have no city get that
city (`city_source` `80-asn-main`, with coordinates when GeoNames places it). It never replaces a city or changes a country.
IPv4 only; an address belongs to the ASN of its longest announced prefix, and a prefix announced by two ASNs belongs to nobody.
Measured on RIPE Atlas it is right 48% of the time (520 of 1,083 gap probes) and fills about 25% of the gap.
`mmdbbuilder gaps` and `mmdbbuilder lookup -in` ignore these cities, so guesses never feed the rDNS pipeline.
`city_pct`, `atlas_city_*` and the holdout city score count the guessed cities like any other (`layer_80_asn_main_*` show the fill alone), so the first build with the fill moves those scores; the publish gate checks `atlas_city_pct` too (limit 1.0 point); the fill never changes a country.

Before `80-asn-main`, `-org-cities` (passed with `-asn-main` when the download wrote `geo/org-cities.csv.gz`) gives an ISP-type network's addresses the PeeringDB organisation city (`81-org-city`); see geo-guesses-and-checks.md.

`mmdbbuilder geo -fallback` (every `build-mmdb` and the holdout build pass it) adds three more guesses for the addresses
that still have a country and no city after `80-asn-main`. Each address gets the first guess that applies, in this order:
`82-asn-likely` (the ASN's main city in that country when it holds at least 70% of the addresses with a city, with no
minimum number of addresses), `84-asn-near` (the nearest city of the same ASN and country, only when it lies in the same
/20; decided per /24 of the cityless part, by the middle address of the /24, the nearer of the piece before and the piece
after wins, on equal distance the bigger piece) and `86-country-main` (the country's main city over all addresses with a
city, with or without an ASN, when it holds at least 30% of them; it also fills addresses that belong to no ASN).
Countries where no city holds 30% are left without a guess (there the country's main city was right for 14 of 273 probes).
All the evidence comes from one snapshot of the merged result taken before the first guess is written, so a guess never
counts as evidence for another guess; with GeoNames only cities it places count, as for `80-asn-main`. Like `80-asn-main`
they only fill, never replace a city or change a country, are IPv4 only, and are ignored by `gaps` and `lookup -in`.
Without the ASN prefixes only `86-country-main` runs. Each guess prints its own `layer <name>: ...` line (so it is in `prefixes`
of the task output) and a note line (`asn-likely: G groups qualified of T, A addresses filled`, `asn-near: A addresses filled`,
`country-main: C countries qualified of T, A addresses filled`). Measured on RIPE Atlas (build of 2026-11-16, within 50 km):
`82-asn-likely` right for 161 of 367 probes (44%), `84-asn-near` 134 of 396 (34%), `86-country-main` 587 of 1,331 (44%);
together +882 right and +1,212 wrong probes (right city of all probes 48.1% to 54.3%, precision of all answers 59.0% to 56.4%).
A sixth guess, `88-asn-far`, is a rung of `-fallback` (with the ASN prefixes): a /24 chunk that `84-asn-near` gave nothing, in a country that has no main city (in practice the United States), gets the city of the nearest piece of the same ASN and country when that piece is in the same /16; a country with a main city is unchanged (`86-country-main` as before). It prints `layer 88-asn-far: ...` and `asn-far: A addresses filled`. It is a weak guess for coverage: on a test build of 2026-11-19 it filled 115.7M addresses (about 87.2% to 90.4% of addresses with a city) and was right for 10 of the 49 RIPE Atlas probes it answers (20%).

A seventh guess, `89-asn-anywhere`, is the next rung of `-fallback` (with the ASN prefixes): a /24 chunk that `88-asn-far` gave nothing (a country with no main city, nearest piece outside the same /16) gets the city of the nearest piece of the same ASN and country, however far away; a country with a main city is unchanged. It prints `layer 89-asn-anywhere: ...` and `asn-anywhere: A addresses filled`. It is weaker than `88-asn-far`: +268.6M addresses, 15% right on 34 RIPE Atlas probes (build of 2026-11-20).

An eighth guess, `89-country-near`, is the last rung of `-fallback` (with the ASN prefixes): what is still without a city in a country with no main city gets, per /24 chunk, the city of the nearest address with a city in the same country, from any network, however far away. It prints `layer 89-country-near: ...` and `country-near: A addresses filled`. It is a blind guess (right for 1 of the 37 RIPE Atlas probes it answers), kept under its own source name so that a user of the file can leave it out.

Another guess, `85-asn-half`, sits between `84-asn-near` and `86-country-main` in `-fallback` (with the ASN prefixes): a /24 chunk that `84-asn-near` gave nothing gets the main city of its ASN and country when that city holds at least half of the group's addresses with a city, in every country. It prints `layer 85-asn-half: ...` and `asn-half: G groups qualified of T, A addresses filled`. Measured 2026-12-03: +15 right and 5 lost RIPE Atlas probes (right city 63.12% -> 63.19%).

`mmdbbuilder geo -holders <holder-cities.csv.gz>` adds a fifth guess, `85-holder-city`, before `86-country-main`: IPv4 address space that no network
announces (not even a prefix announced by several ASNs) and that lies inside a block whose holder has a known city gets that city, when the block's
country is the country of the address. The file is `sync-arin-whois`'s holder blocks file (the registrant city of ARIN records wider than a /20, in the
layer format); the most specific block decides. `-holders` needs `-asn-main`, which says what is announced. `download` fetches the file from
`internal/arin/holder-cities.csv.gz` into `/var/lib/openipdata/geo/` (outside the layers directory; a missing object, one older than 14 days or a fetch
error only skips the guess and shows as `85-holder-city` in `skipped_layers`), and `build-mmdb` and the holdout build pass it when the ASN prefixes are
there and the file can be read (`holder_city` in the task output). It follows the rules of the other guesses (only fills, never evidence for another
guess, ignored by `gaps` and `lookup -in`) and prints `layer 85-holder-city: ...` and `holder-city: B blocks, A addresses filled`. Its accuracy is not
measured: no RIPE Atlas probe sits in unannounced space; on announced space the registrant city of such records was right for 26% of probes (a /19 to
a /16) and 9% (wider than a /16). On the build of 2026-11-19 with the records of 3,589 lookups it filled 182.2M addresses.

`mmdbbuilder geo -rtt-country <speedtest-rtt.csv.gz>` (needs `-geonames`) is a speed-of-light check of the country, run after all layers and before the
guesses. M-Lab's speed test gives the lowest reply time r (ms) between a server and each client /24; the client is at most `(r+1) * 102.1 + 300` km from
the server. When no GeoNames place of a /24's country is that close to a server that answered it, the country is impossible, and the /24 takes the country
of its fastest server (country only, no city; the guesses then fill a city), but only when that country passes the same test for every server of the /24.
The file is `import-mlab-sites`'s second file (`internal/mlab/speedtest-rtt.csv.gz`); `download` fetches it into `/var/lib/openipdata/geo/` (a missing
object, one older than 45 days or a fetch error only skips the check and shows as `rtt-country` in `skipped_layers`), and `build-mmdb` passes it only
with the GeoNames copy and when the file can be read (`rtt_country` in the task output, `rtt_country_changed` = /24s changed); the retry without GeoNames and
the holdout build have no check. It prints `rtt-country: R rows, S skipped, N /24s, C /24s changed, P parts changed`. Measured on RIPE Atlas: +12 right and
-0 lost probes (right country 97.34% -> 97.43%); 5,329 /24s change country.

`mmdbbuilder geo -ping-country <hosting-rtt.csv.gz>` (needs `-geonames`) is a second speed-of-light check of the country, run right after `-rtt-country`
and before the guesses, with ping times from 27 Google Cloud regions to the .1 of every /24 of the hosting networks (`sync-hosting-ping`, R2 key
`internal/ping/hosting-rtt.csv.gz`). Each time r (ms) is a disk of `r * 100 + 100` km around its region; GeoNames places are grouped in quarter-degree
cells per country, weighted by population. A /24 with at least 3 times whose country has no cell inside every disk takes the country that holds at least
half of the weight of the possible cells (country only; the guesses then fill a city); otherwise it stays. `download` fetches the file into
`/var/lib/openipdata/geo/` (missing, older than 45 days or a fetch error only skips it: `ping-country` in `skipped_layers`); `build-mmdb` passes it only
with the GeoNames copy (`ping_country`, `ping_country_changed`); the retry without GeoNames and the holdout build have no check. It prints
`ping-country: R rows, S skipped, N /24s, C /24s changed, P parts changed`. Measured with the real builder on the layers of 2026-11-25 and the answers of a
Google Cloud test around the hosting Atlas probes: right country 97.40% -> 97.63% (+33 right, -1 lost probes), right city +21 net.

`mmdbbuilder geo -ping-city <hosting-rtt.csv.gz>` (needs `-geonames`) gives the same file to the city check of `-rtt-city`: its times of at most 30 ms
(longer ones change nothing) are more disks for the same /24, with the same rules, so the check runs with either file. The builder prints
`ping-city: R times, S skipped, N /24s`; `build-mmdb` passes the flag right after `-ping-country` (`ping_city`, `ping_city_networks`). Measured with the real builder on the layers of 2026-11-25 with the first
ping file: +14 right, -2 lost probes, right city 61.49% -> 61.57%, right country unchanged.

`mmdbbuilder geo -anycast <hosting-rtt.csv.gz>` (needs `-geonames`; `mmdbbuilder/anycast.go`) marks anycast /24s, the last step of the build (after the guesses and the city check). It reads the ping file through the same reader as `-ping-country` (same file checks, same sites, same minimum of 3 placed columns and 3 times a row). A /24 is anycast when some pair of sites i, j that both answered has `distance(i, j) - 100 km * (t_i + t_j) >= 1000 km` (light in fibre covers about 100 km per ms of round trip; `anycastKmPerMs`, `anycastMarginKm`). Measured on 2026-12-05 on the real file: 13,094 /24s break the limit with no margin (12,955 of them by 3000 km or more, 15 by under 200 km); 13,033 pass the 1000 km margin (the 61 borderline ones, 15 under 200 km and 46 between 200 and 1000 km, stay unmarked), almost all of them Google Cloud, Cloudflare (1.1.1.0/24 included), Amazon, Imperva, Fastly, Google, Akamai and Microsoft, only 6 Hetzner, DigitalOcean, Linode or Vultr. A marked /24 that has a record gets the same record plus `anycast` = true; no other key changes, a /24 with no record gets nothing. Information only: it never changes a country or a city. The builder prints `anycast: R rows, A /24s anycast, M /24s marked, N without a record` (or `anycast: skipped: fewer than 3 site columns that GeoNames places`); `build-mmdb` passes the flag with the ping file exactly when it passes `-ping-city` and puts M in `anycast_networks`. `convert` writes `traits.is_anycast` = true (the GeoIP2 City field) only for a marked /24. The ping checks cannot be fooled by it: the disks of two sites of an anycast /24 do not meet (the margin is above the 200 km of the two disk margins), so the ping country check finds no possible cell and keeps the country, and the city check finds no city inside every disk and keeps the city (counted as kept). Only when one of the two sites answered in more than 30 ms (not used by `-ping-city`) could the remaining disks still change a city.

Every layer is one file in one format: gzipped CSV in the geofeed (RFC 8805) layout with the header
`prefix,country,region,city,source` (`source` is free text: the feed URL, `whois:<registry>`, or empty).
The file name carries the order: `10-rir.csv.gz`, `20-ipverse.csv.gz`, `25-bgp.csv.gz`, `30-pdb.csv.gz`,
`35-speedtest-site.csv.gz`, `36-mlab.csv.gz`, `36-same-router.csv.gz`, `37-whois-arin.csv.gz`, `37-whois-text.csv.gz`, `38-asn-geofeed.csv.gz`, `39-github-geofeeds.csv.gz`, `40-hosting.csv.gz`, `50-ix.csv.gz`, `60-whois.csv.gz`, `68-cloud-regions.csv.gz`, `70-geofeeds.csv.gz`, `75-location-fixes.csv.gz`. `download` empties
`/var/lib/openipdata/geo/layers/` and writes each source's file there through one shared writer (via a
`.tmp` file); the two R2 layers are downloaded as they are. The build passes every `*.csv.gz` in the
directory, sorted by name, to `mmdbbuilder geo`, which has one reader for the format (columns found by
header). There is no list of layers in the build: the only per-layer rules are in one table keyed by
layer name (`layerRules`): `25-bgp`, `30-pdb`, `35-speedtest-site`, `36-mlab`, `36-same-router`, `37-whois-arin`, `37-whois-text`, `38-asn-geofeed` and `39-github-geofeeds` `-same-country`, `40-hosting` `-first-country`, `60-whois`, `68-cloud-regions` and
`70-geofeeds` `-within-first`, `75-location-fixes` `-same-country`; a rule for a file that is not there is not passed. One rule holds for every layer and needs no flag: an IPv4 row
with a country and no city leaves a network as it is when the network has the same country and a city that another layer wrote, so a
geofeed row that only names the country does not erase the city of a layer below it (it still replaces a record of another country and a
city of its own layer's broader row; IPv6 rows replace as before: the rule was measured on IPv4 only). Measured with the real builder on the layer files of the build of 2026-11-20 (id 62): the records of 419 RIPE Atlas probes change from a guess to a layer's city (187 `36-mlab`, 91 `30-pdb`, 39 `60-whois`, 33 `37-whois-text`, 26 `35-rdns-wide`), +37 right and -9 lost probes (right city 59.56% -> 59.75%, precision 60.70% -> 60.89%); 21.2M addresses go from a guess to a layer's city and 0.56M more addresses have a city.

| Task | Runs after | Does |
|---|---|---|
| `download` | | empties the layers directory and rebuilds the layer files: RIR stats and geo-ip-blocks from the web, PeeringDB rows and exchange prefixes from Postgres, the whois and geofeed layers from R2. Of `public.asn.json` the `download` task reads only the `prefixes` object (an SQL fragment shared with the announced-prefix read; a document Postgres cannot read as JSON makes the read repeat with the whole json) |
| `build-mmdb` | `download` | makes the GeoNames copy available, runs `mmdbbuilder geo` on all the layer files (with `-geonames` when the copy is there, `-geonames-all` with the full GeoNames list when its copy is there, `-asn-main` when `download` saved the ASN prefixes, and always `-fallback`) → `ip2geo-openipdata-<date>.mmdb`; the output says `coordinates: on` or `skipped: <reason>`, with the counts of placed and unplaced cities, `geonames_all`: `on`, `skipped: no GeoNames`, `skipped: no full list` (no download and no copy) or `skipped: full list unreadable` (a copy was fetched and rejected, or the builder could not read it) and `geonames_all_placed` (the names a city placed from the full list, `-geonames-all`; a bad copy never fails the build; measured 2026-11-27: 6,306 names placed, RIPE Atlas +44 right and 1 lost probes, `atlas_city_pct` 62.02 -> 62.33), `asn_main`: `on`, `skipped: no ASN prefixes` or `skipped: ASN prefixes unreadable` (a bad file never fails the build), `holder_city`: `on`, `skipped: no ASN prefixes`, `skipped: no holder blocks` or `skipped: holder blocks unreadable` (`-holders`, the guess `85-holder-city`), `rtt_country`: `on`, `skipped: no GeoNames`, `skipped: no reply times` or `skipped: reply times unreadable` (`-rtt-country`), and `fallback`: `on` (the guesses `82-asn-likely`, `84-asn-near`, `85-asn-half` and `86-country-main`; without the ASN prefixes only the last one runs) |
| `evaluate` | `download`, `build-mmdb` | scores the MMDB and the reference databases (DB-IP, MaxMind GeoLite2) against RIPE Atlas (country and city) and our MMDB against a geofeed holdout (`mmdbbuilder eval`) and stores the scores in `public.geo_eval` |
| `publish` | `download`, `build-mmdb`, `evaluate` | checks the scores against the last published ones, converts the stamped flat MMDB with `mmdbbuilder convert` into the GeoLite2-City layout (`openipdata-org-ip2geo-<YYYYMMDD>.mmdb`, database type `OpenIPData-City`; a failure fails `publish` before anything is uploaded; if only the GeoNames part fails it is converted again without GeoNames), uploads that file to R2 under `<YYYY-MM-DD>/`, replaces `openipdata-org-ip2geo.mmdb` on the rolling GitHub release, marks the scores as published, pings `HC_PING_GEO` if set, then starts a light `build-asn-data` run (`scores_only`) that refreshes only the `geo_scores` table of the ASN SQLite file (`asn_run`: `started` or `failed`; a failed start never fails the task). The flat file is never uploaded |

A problem with the evaluation itself (holdout, `mmdbbuilder eval`, Postgres) does not fail the
`evaluate` task: it is logged and stored in its output as `error`, and `publish` then refuses with
a non-retryable error until a run with `{"force_publish": true}`. A retry of `evaluate` replaces the
unpublished `public.geo_eval` row of the same date.

Metadata: at its end `evaluate` stamps the built MMDB in place (`mmdbbuilder stamp`, through a `.tmp`
file and a rename), so the file that `publish` converts (the conversion carries the description over) carries its own numbers. `description.en` becomes
`openipdata.org ip2geo, built <date> <time> UTC` and `description.openipdata` holds a compact JSON
object: `built_at`, `date_tag`, `eval_id`, `metrics` (the `public.geo_eval` scores) and `eval_error` when the evaluation failed. Only the metadata
section is rewritten; the search tree and the data are byte for byte the same, so lookups are
unchanged. Read it with Node `maxmind`: `JSON.parse(reader.metadata.description.openipdata)`, or Go:
`reader.Metadata.Description["openipdata"]`. A stamp failure does not block publishing: the task
output has `stamp` (`stamped` or `failed: <reason>`) and the unstamped file is converted and published.

- Layers, in order (`38-asn-geofeed`, optional, is described after the list):
  1. `10-rir`: the five RIRs' delegated stats: the country each block was delegated to (IPv4 and IPv6);
  2. `20-ipverse`: ipverse/geo-ip-blocks (CC0): the country in registration records (IPv4 only);
  3. `30-pdb`: PeeringDB: country and city for every announced prefix of an ASN that has one dominant
     city in `public.asn_geo_pdb` and the same country in `public.asn`. An ASN that
     `build-asn-data` has not seen in its source for 7 days (`public.asn.seen_at`) is left out;
     a NULL `seen_at` counts only until the first run has stamped some row. This layer only refines:
     its rows apply where layers 1 and 2 gave the same country or none, so an ASN's city does
     not replace more specific networks registered in another country. Global-scope networks
     are kept: leaving them out (tried on 2026-11-10) halved the holdout city score;
  4. `40-hosting`: hosting networks: every announced prefix (same `seen_at` rule as layer 3) of an
     ASN with PeeringDB type `Content` (PeeringDB's type for hosting, cloud and content networks),
     a scope other than `Global`, and facilities that are all in one city (`public.asn_geo_pdb.fac_city`
     and `fac_country`) gets that facility city and country. It may change the country (it is not a
     `-same-country` layer), because a hoster's small blocks are often registered to a customer's country
     (an OVH /24 registered in IT whose servers are in FR), but only back to the delegated one
     (`-first-country`): a row applies only to the addresses where layer 1 gives the facility's country
     (a broader row is split), because PeeringDB facility lists can be incomplete and the layer must not
     move a network to a country its RIR did not delegate it to. It is narrow on purpose: measured, the
     registration country is still right in most cases, so only networks that sit in a single place
     qualify, and the dominant-city rule of layer 3 (which also counts exchanges) is not used here.
     While the facility columns do not exist or no network matches (before `sync-peeringdb` has run
     with them), `download` skips this layer like the exchange layer; there is no minimum otherwise;
  5. `50-ix`: PeeringDB internet exchange peering LAN prefixes (`public.geo_ix_pdb`): the exchange's country
     and city. A plain layer: it replaces what layers 1 to 4 put under those prefixes. An exchange
     without a city is left out of the layer (the layer is there for the exchange's city).
     While the table does not exist or has no rows (before `sync-peeringdb` has run once with the
     exchange prefixes), `download` logs a warning and skips this layer;
  6. `60-whois`: whois geoloc rows that `sync-geofeeds` left in R2 at
     `internal/layers/60-whois.csv.gz`: the most populous place within 25 km of the `geoloc:`
     point of RIPE, APNIC and AFRINIC inetnums of at most 65,536 addresses. It is downloaded as it is.
     A plain layer, below the geofeeds, with the same guard (`-within-first`): a row
     broader than one RIR block is skipped. Like the geofeeds, it may change a network's country
     (no `-first-country`): the inetnum's own country is usually right (measured: 4% of geoloc /24s
     lie in another country than the geofeed truth). A missing object skips the layer like the
     exchange layer; there is no minimum row count. A file without a usable row would fail the build
     (`mmdbbuilder` rejects an empty layer), but `sync-geofeeds` never uploads one;
  7. `70-geofeeds`: the geofeed rows that `sync-geofeeds` left in R2 at `internal/layers/70-geofeeds.csv.gz`.
     A row broader than one RIR block (layer 1)
     is skipped (`-within-first`), so a feed cannot change the country of networks that belong
     to someone else; a row inside a block, or equal to it, is used. Required.
- `38-asn-geofeed` (optional, `-same-country`: it adds cities, never changes a country) extends an ASN's own
  geofeed evidence to its other prefixes. After the R2 layers are in, `download` reads the announced prefixes of
  `public.asn` once (same `seen_at` rule as layer 3; saved as `geo/asn-prefixes.csv.gz`, outside the layers dir),
  gives each `70-geofeeds` row that has a city to the ASN of the longest announced prefix containing it (a
  prefix announced by more than one ASN is ignored; a row broader than the announcement is ignored), and weighs
  the rows per ASN and address family by addresses (IPv4) or /64s (IPv6). When one city has at least 80% of the
  weight of all its attributed rows (rows without a city count in the total), comes from at least 2 rows, and those rows cover at least half of the ASN's announced addresses in that family, every announced prefix of the ASN in that family gets it (source
  `asn:<number>`). The rows also carry the city's US state in the region column (`US-XX`) when the geofeed rows of that
  city name one: the state is tallied with the same weight as the city and written when the top state holds at least 80%
  of the city's whole weight (rows without a state count against it), else the region stays empty, so the builder places
  the city in that state and not at a namesake elsewhere (Madison in Connecticut, not Wisconsin). Measured on the build of 2026-11-25: 453 decisions get a state, 4,743 of 21,073 rows carry one. The holdout build recomputes the layer from the kept feeds, so held-out feeds do not leak into it.
- `25-bgp` (optional, `-same-country`, below `30-pdb` on purpose: every other evidence layer replaces it where it has rows, so it
  only shows where nothing else gives a city; measured, where both answer the community city is not better than PeeringDB or
  the geofeeds) is the city that BGP community values stand for. `download` fetches `internal/bgp/communities.csv.gz`
  (written by `sync-bgp`) with the same Stat, ETag and saved-copy rule as the R2 layers (saved as
  `geo/downloads/bgp-communities.csv.gz`; it is not a layer file) and, once the geofeed layer is there, computes the layer:
  1. a prefix of the file owns its addresses minus the more specific prefixes of the file;
  2. a prefix has a known city when `70-geofeeds` rows that have a city cover at least 50% of its owned addresses and at
     least 80% of those covered addresses are in one city (country and normalised name; a more specific feed row wins,
     of a repeated prefix the last row);
  3. a value is a rule when at least 3 known prefixes carry it, at least 80% of them are in its top city and at least 90%
     in its top country;
  4. every prefix that has at least one rule among its values and whose rules all name the same city gets that city
     (the city's country); a disagreement gives nothing;
  5. rows are written for the owned parts only, split into prefixes, in address order (source `bgp`).
  The object missing, older than 3 days, any R2 error, an unreadable file or no rows skip the layer (`skipped_layers`, a
  warning); unlike `60-whois` and `70-geofeeds` this never skips the `HC_PING_GEO` ping. The holdout build recomputes
  the layer from the kept feeds, so held-out feeds do not leak into it. The task output has `bgp_rules`,
  `bgp_known_prefixes` and `bgp_prefixes`. Measured on RIPE Atlas (a stand-in geofeed layer, only where the
  published MMDB had no city): 739 gap probes answered, 389 within 50 km (52.6%), 195 million addresses filled, in about 3 seconds
  and 460 MB of memory.
- `35-speedtest-site` (optional, `-same-country`, between `35-rdns-wide` and `36-mlab`, so `36-mlab` and every later layer replace it) is the city of the
  M-Lab speed test server for a client /24 whose lowest reply time to it is at most 5 ms, written by `import-mlab-sites` (above) at
  `internal/layers/35-speedtest-site.csv.gz` in the private R2 bucket. `download` fetches it with the same Stat, ETag and saved-copy rule as the other
  R2 layers (saved in `geo/downloads/`) and puts it in the layers dir as it is. The object missing, older than 45 days or any fetch error skips the
  layer (`skipped_layers`, a warning); this never skips the `HC_PING_GEO` ping. The holdout build passes the layer as it is (it is not learned from the
  geofeed rows and reads no MMDB). Measured with the real builder on a rebuild of the database of 2026-11-19 from an export of 21 days (3.05M rows, 1.66M
  client /24s): 401,813 rows; +63 right and -13 lost RIPE Atlas probes (right city 59.14% -> 59.49%, precision 60.33% -> 60.67%), the layer's own city right
  for 64% of the 372 probes it answers; 44 of the gained and 5 of the lost probes are records the layer took itself, the rest comes through the guesses,
  which learn from the new cities. Limits of 2 to 10 ms were measured: 3 ms +46 and -7, 8 ms +72 and -20, 9 ms +77 and -20, 10 ms +80 and -28; above 5 ms
  an added answer is right 27% to 40% of the time. Against the cities of `36-mlab` the site city lost 6 probes net at 5 ms, so the layer sits below it.
  One site city of 80 is not a GeoNames place (`San Francisco Bay Area`) and gets no row.
- `36-mlab` (optional, `-same-country`, between `35-rdns-wide` and `38-asn-geofeed`, so every later layer replaces it) is the city of the router hops
  before each client /24, written by `import-mlab` (above) at `internal/layers/36-mlab.csv.gz` in the private R2 bucket.
  `download` fetches it with the same Stat, ETag and saved-copy rule as the other R2 layers (saved in `geo/downloads/`) and puts
  it in the layers dir as it is. The object missing, older than 45 days (the export is made by hand about monthly) or any fetch error
  skips the layer (`skipped_layers`, a warning); this never skips the `HC_PING_GEO` ping. The holdout build passes the layer as it is: it
  does not learn from the geofeed rows directly, but its MMDB-hop part reads the published MMDB (which holds geofeed cities), like the
  MMDB hop votes of `35-rdns-wide`.
- `36-same-router` (optional, `-same-country`, between `36-mlab` and `37-whois-arin`, so every later layer replaces it) is written by `import-mlab` (`locate`) at
  `internal/layers/36-same-router.csv.gz` in the private R2 bucket: when all the well-located client /24s behind a router share one city, the weakly located
  client /24s behind that router take that city (rule below, "Router layer"). `download` fetches it with the same Stat, ETag and saved-copy rule as `36-mlab`; the
  object missing, older than 45 days or any fetch error skips the layer (`skipped_layers`, a warning) and never skips the `HC_PING_GEO` ping. The holdout build
  passes the layer as it is. `mmdbbuilder gaps` counts its /24s as no city.
- `37-whois-arin` (optional, `-same-country`, between `36-mlab` and `37-whois-text`, so every later layer replaces it) is the registrant city of the
  ARIN records of at most a /20, and of at most a /16 when the holder is a school, university or local government, that GeoNames places in the record's own state, written by `sync-arin-whois` (above) at
  `internal/layers/37-whois-arin.csv.gz` in the private R2 bucket. `download` fetches it with the same Stat, ETag and saved-copy rule as the other R2
  layers (saved in `geo/downloads/`) and puts it in the layers dir as it is. The object missing, older than 14 days or any fetch error
  skips the layer (`skipped_layers`, a warning); this never skips the `HC_PING_GEO` ping. The holdout build passes the layer as it is: it is not
  learned from the geofeed rows. Measured on RIPE Atlas: +197 right and -37 lost probes, the layer's city right for 61% of 531 rows.
- `37-whois-text` (optional, `-same-country`, between `37-whois-arin` and `38-asn-geofeed`, so every later layer replaces it) is the city named by the
  `descr:` and `netname:` lines of a RIPE or AFRINIC inetnum, or by the `city:` line of a LACNIC one, written by `sync-geofeeds` (above) at `internal/layers/37-whois-text.csv.gz` in the
  private R2 bucket. The description names a place, but the record's country may be the holder's, so it adds cities and never changes a country.
  `download` fetches it with the same Stat, ETag and saved-copy rule as the other R2 layers (saved in `geo/downloads/`) and puts it in the
  layers dir as it is. An object older than 14 days, a missing object or any fetch error skips the layer (`skipped_layers`, a warning); a missing
  object or a fetch error never skips the `HC_PING_GEO` ping (the layer may be off on purpose). An object that exists and is older
  than 3 days (`rowsMaxAge`: `sync-geofeeds` renews it every night, so it is failing) is still used up to 14 days, but it is in
  `stale_layers` and skips the ping, so the owner is alerted. It is not one of the layers
  `download` must have (not in the `60-whois`/`70-geofeeds` list). The holdout build passes the layer as it is: it is not learned from the
  geofeed rows, so held-out feeds do not reach it. Measured on RIPE Atlas (build of 2026-11-16): +384 right and -81 lost probes (net +303).
- `39-github-geofeeds` (optional, `-same-country`, between `38-asn-geofeed` and `40-hosting`, so `40-hosting`, `50-ix`, `60-whois`, `65-rdns`, `67-rdns-names` and `70-geofeeds` replace it) is
  the rows of the geofeed files found in public GitHub repositories, written by `sync-geofeeds` (above) at `internal/layers/39-github-geofeeds.csv.gz` in the private R2 bucket. It adds
  cities and never changes a country. `download` fetches it with the same Stat, ETag and saved-copy rule as the other R2 layers and puts it in the layers dir as it is. An object
  older than 14 days, a missing object or any fetch error skips the layer (`skipped_layers`, a warning) and never skips the `HC_PING_GEO` ping. The holdout build leaves
  the layer out (a copy of a held-out feed that differs by a row or by row order would bring the held-out cities back); the real build passes it. Measured on RIPE Atlas: +32 right and -7 lost probes where our city was weak, a guess or missing; right for 61% of 88 probes; against `70-geofeeds` cities it lost 4 probes and
  gained none, so it sits below them.
- `68-cloud-regions` (optional, `-within-first`, between `67-rdns-names` and `70-geofeeds`: a real geofeed row replaces it, and it replaces the
  router, customer-name and whois layers; it may change a country, because the region is the operator's own statement of where a range is) turns
  Amazon's region file (`https://ip-ranges.amazonaws.com/ip-ranges.json`: address ranges with a region code such as `eu-west-1`, no country, no city) into cities,
  IPv4 only (`ipv6_prefixes` is ignored). Amazon's city of a region is learned from the geofeed layer, nothing is hand-written (Oracle, below, uses a table). `download` fetches the file
  into `geo/downloads/aws-ip-ranges.json` (shared downloader, body capped at 32 MB; a failed fetch uses the saved copy while it was confirmed less than 14 days ago) and computes the layer from it and `70-geofeeds`:
  1. parse (streamed, so a body with too many entries is rejected without decoding it whole): at most 200,000 entries; the label of an entry is its `network_border_group` when that is a non-empty string, else its `region` (Local Zones and Wavelength zones carry the parent region in `region` and the real place only in the border group, so a zone is its own group and never gets the parent's city); an entry needs a label of `[a-z0-9-]{1,48}` (lower-cased) and a masked public IPv4 prefix of /8 to /32, else it is skipped and counted; fewer than 1,000 valid entries is not the file;
  2. disjoint: the most specific prefix decides an address's label (the same prefix twice: the first, but the pseudo label `GLOBAL` never wins over a real one); `GLOBAL` gets no row, but a more specific `GLOBAL` prefix or zone still takes its addresses out of a region; neighbouring prefixes are not merged, so a row is never broader than an entry of the file;
  3. learn: the addresses a geofeed row with a city owns (its prefix minus the more specific rows inside it; a repeated prefix: the last row) and that lie in a label's ranges are counted per city (case-insensitive; written with the most common spelling that has a lower-case letter); a label qualifies with at least 4,096 such addresses (a small zone gets no row) and a main city that holds at least 80% of them;
  4. rows: every range of a qualifying label, split into prefixes, with that city and country, source `cloud-regions:aws:<label>`; the region column is `US-XX` when at least 80% of the main city's learned addresses in that label come from geofeed rows that name that state (rows without a state count against it), else empty, so the builder places Boardman in Oregon and not in Ohio (Oracle's rows keep an empty region); measured with Amazon's file of 2026-11-27: 51 of 97 qualifying labels get a state, 5,465 of 17,485 rows carry one. A row broader than one `10-rir` prefix is dropped by the builder (`-within-first`) and shows in the builder's skipped count for the layer.
  The same layer file also holds Oracle Cloud's rows (`https://docs.oracle.com/en-us/iaas/tools/public_ip_ranges.json`, saved as `geo/downloads/oracle-ip-ranges.json`, fetched and capped the same way; at least 300 valid entries, an entry broader than a /12 is not used). Oracle publishes no geofeed, so the city of a region comes from a fixed table of 45 regions in `hatchet/geo/oracleregions.go` (Oracle's own location of each region: `uk-cardiff-1` is in Newport); a region that is not in the table gets no row, source `cloud-regions:oracle:<region>`. The rows of both operators are sorted by prefix.
  Each operator is handled on its own: no geofeed layer (Amazon only), no usable file or copy, or no region with a city leaves that operator out (one log line, its name in `cloud_regions_left_out`); only with no row at all is the layer skipped (`skipped_layers`, a warning). It never skips the `HC_PING_GEO` ping. The task output has `cloud_regions`, `cloud_regions_seen` and `cloud_regions_states` (regions whose rows carry a state), summed over the operators. The holdout build takes only the operators that have a row in this run's layer file.
  The holdout build recomputes the layer from the kept feeds and the saved region file (it never fetches) and leaves it out when that gives no rows. Measured on the build of 2026-11-18 by a script, not by the builder: the file holds 102.1M IPv4 addresses, 79.9M already
  have a geofeed city and 20.6M none; the geofeed rows put 97 to 100% of their addresses in one city in each of the 42 regions; the layer gives a place to 16.5M addresses and corrects the country of 14.1M.
- The optional layers are `25-bgp`, `35-rdns-wide`, `35-speedtest-site`, `36-mlab`, `36-same-router`, `37-whois-arin`, `37-whois-text`, `38-asn-geofeed`, `39-github-geofeeds`, `40-hosting`, `50-ix`, `60-whois`, `65-rdns`, `67-rdns-names`, `68-cloud-regions` and `75-location-fixes`. One that is not in the build this run (no rows,
  no R2 object, or named in `skip_layers`) has no file, is listed in `skipped_layers` in the task output with a
  warning in the log, and is not passed to `mmdbbuilder` in the real build or the holdout build (both
  list the same directory). The rest of the sources are required and fail the run as before.
  An R2 layer (`60-whois`, `70-geofeeds`) that is missing or older than 3 days (`stale_layers` in the output)
  is still used, with a warning, but `publish` then skips the `HC_PING_GEO` ping.
- The RIR stats' `ZZ`, `EU` and `AP` are not countries: those blocks give no country, but they
  still count as delegated blocks for the `-within-first` rule.
- Within a layer a more specific prefix wins, and for a repeated prefix the last row wins.
  `export-rows` writes the rows that a whois block backs last, so they win over the same
  prefix in another feed.
- `mmdbbuilder geo` skips, with a warning, a row with an IPv6 prefix outside `2000::/3` (the
  tree keeps IPv4 space at `::/96`), and leaves out a city that is over 100 bytes or not plain
  text, and prints how many per layer (`layer <name>: <n> cities left out`).
- Downloads are cached in `/var/lib/openipdata/geo/downloads/` (`Last-Modified` and ETag). When
  a server fails, a copy it gave or confirmed in the last 3 days is used; otherwise the task
  fails. A source that is too small (under 1,000 blocks per RIR, 200 countries, 100 PeeringDB
  ASNs, 200 exchange prefixes written to the layer) also fails the task; an exchange table with no
  rows at all is an exception (skipped, see layers 4 and 5), and so is a missing whois geoloc object (layer 6). `build-geo-data` only reads
  `public.asn_geo_pdb` and `public.geo_ix_pdb`; it only creates `public.geo_eval` (its own table) and changes no other table.
- The health check ping skipped for a missing or old R2 layer (see above) makes the health check report
  that `sync-geofeeds` has stopped delivering.
- Outputs land in `/var/lib/openipdata/out/geo/<date>/`; the newest 3 builds are kept. The MMDB
  is always at `https://github.com/shingrus/openipdata.org/releases/latest/download/openipdata-org-ip2geo.mmdb`.
- Needs `PGSQL` and `R2` always, and `GITHUB_TOKEN` to publish; a missing setting fails
  `download` without retries. `MAXMIND_LICENSE_KEY` is optional (see below). Manual runs can pass
  `{"skip_publish": true}` (or `run-geo -skip-publish`) to build and evaluate without uploading,
  and `{"skip_layers": ["40-hosting.csv.gz"]}` to leave an optional layer (`37-whois-text.csv.gz`, `40-hosting.csv.gz`, `50-ix.csv.gz`, `60-whois.csv.gz`) out of the build
  and the holdout build; any other name fails `download` without retries.
- It only reads the ASN tables, so it has its own `geo` concurrency limit.

#### Evaluation and publish gate

`evaluate` runs `mmdbbuilder eval` (IPv4 only; all MMDB reading is there) on the MMDB that
`build-mmdb` wrote and inserts one row into `public.geo_eval` (`id`, `run_at`, `date_tag`, `metrics`
as JSON, `published`), with `published = false`. `publish` sets it to true after a successful publish.
`build-geo-data` is the table's only writer.

References, refreshed into `/var/lib/openipdata/geo/eval/` with conditional downloads; a reference
that cannot be fetched falls back to its cached copy, and with none it is skipped and reported in the
task output (its scores are then left out of `metrics`, never zero):

| Reference | Source | Used for |
|---|---|---|
| DB-IP Lite city (CC BY 4.0) | `https://download.db-ip.com/free/dbip-city-lite-YYYY-MM.mmdb.gz`, this month's, last month's if not out yet | country and city agreement |
| MaxMind GeoLite2 City (GeoLite EULA, attribution required) | `https://download.maxmind.com/app/geoip_download?edition_id=GeoLite2-City&license_key=...&suffix=tar.gz`, needs `MAXMIND_LICENSE_KEY`; skipped without it; no request while the local archive was checked less than 3 days ago (30 downloads a day) | country and city agreement, rating scores |
| RIPE Atlas probes | `https://ftp.ripe.net/ripe/atlas/probes/archive/meta-latest` (daily JSON, bzip2): connected probes with a public IPv4 address and a country, kept as `atlas-probes.csv` (`ip,country,lat,lon`) | per-probe country and city accuracy |
| GeoNames `cities1000` (CC BY 4.0, attribution: GeoNames, geonames.org) | `https://download.geonames.org/export/dump/cities1000.zip`, `cities1000.txt` unpacked; own copy in the eval dir, no request while the local archive was checked less than 7 days ago | places our city names for `atlas_city_pct`, and gives the MMDB records their `latitude` and `longitude` (the `build-mmdb` task fetches it first; a failed download only skips the coordinates) |
| GeoNames `allCountries` (CC BY 4.0, attribution: GeoNames, geonames.org) | `https://download.geonames.org/export/dump/allCountries.zip`, kept as the zip (about 400 MB, cap 1 GB); own copy in the eval dir, no request while the local archive was checked less than 7 days ago | `mmdbbuilder geo -geonames-all` looks up the city names `cities1000` does not place (populated places and administrative divisions of level 2 to 5, a name with two far apart candidates stays unplaced), and `convert -geonames-all` adds their id and time zone; a failed download only skips it |
| Geofeed holdout | a frozen 10% of the feeds (`public.geofeed_urls` rows with `id % 10 = 0` first seen before 2026-11-11, so the sample does not move when the feed list changes) are left out of a second build, `holdout.mmdb`, with the real build's arguments | how well the lower layers guess what operators declared |

The MaxMind key is a secret and sits in the download URL: every error of that
request is replaced by a fixed message (an HTTP status stays), so it never reaches a log, a task
output or a returned error. Attribution for the references when their numbers are shown: DB-IP Lite by
DB-IP.com (CC BY 4.0); this product includes GeoLite2 data created by MaxMind; city places from GeoNames (geonames.org, CC BY 4.0).

The holdout is scored on the held-out IPv4 rows (`holdout-truth.csv`: `prefix,country,city,feed`, the feed being its row id in `public.geofeed_urls`; `mmdbbuilder eval` takes the last column as optional) that no
kept row covers or lies inside, so it measures the lower layers, not the overlap of two feeds. The
score looks up the first address of each prefix.

Metrics (percentages with 2 decimals; address-weighted unless said otherwise):

| Metric | Meaning |
|---|---|
| `country_pct`, `city_pct` | share of the IPv4 space in the RIR layer (`10-rir.csv.gz`) that has a country, a city |
| `dbip_country_agree_pct` | our country equals DB-IP's, over addresses both have a country for |
| `dbip_city_agree_pct` | our city equals DB-IP's (case-insensitive, trimmed), over addresses where both have a city and the same country |
| `maxmind_country_agree_pct`, `maxmind_city_agree_pct` | the same for MaxMind GeoLite2 City |
| `vendor_consensus_country_agree_pct` | over addresses where at least two of the references given have a country and a strict majority of them agree, how often we have that country |
| `atlas_probes`, `atlas_country_pct` | per probe: probes in the file; share whose country we have right (no answer counts as wrong) |
| `atlas_city_probes`, `atlas_city_pct`, `atlas_city_unresolved` | per probe with coordinates: probes scored; share where we name a city whose place is within 50 km of the probe (the place is the record's own `latitude` and `longitude` when it has valid ones, else the GeoNames place of the name: country + name, the most populous on a clash; name, ascii name and alternate names; no answer, no city or an unplaced city is a miss); probes where we named a city that has no coordinates and GeoNames could not place. Left out without `-geonames` |
| `holdout_prefixes`, `holdout_country_pct`, `holdout_city_pct` | per held-out prefix: prefixes scored; share with the right country; share with the right city among those that name one |

Rating scores: every reference `X` (`dbip`, `maxmind`) is scored like ours, against the
same truth, with its own data as it is:

| Metric | Meaning |
|---|---|
| `X_country_pct`, `X_city_pct` | share of the IPv4 space in the RIR layer that `X` has a country, a city for |
| `X_atlas_country_pct` | per probe: share whose country `X` has right (same probes as `atlas_probes`) |
| `atlas_city_answered`, `atlas_city_precision_pct` | coverage versus accuracy: probes where we named a city GeoNames could place (an unplaced city is not answered), and the share of those within 50 km (`atlas_city_pct` is hits over all probes, so it mixes coverage and precision; precision is hits over answered). Left out without `-geonames` |
| `X_atlas_city_answered`, `X_atlas_city_precision_pct` | same for `X`: probes where `X` names a city with its own coordinates, and the share of those within 50 km |
| `layer_<src>_holdout_city_answered`, `_right`, and `holdout_city_unanswered` | ours only, the holdout city score by `city_source` (same key rule as the Atlas keys below): held-out rows with a city whose record has a city from that layer, and how many of those are right (the same comparison as `holdout_city_pct`; `_right` is written, also as 0, when `_answered` is above 0); `holdout_city_unanswered` counts the rows whose record has no city. Answered plus unanswered is the number of rows with a city; the right counts add up to `holdout_city_pct`'s numerator. |
| `holdout_feed_<id>_city_rows`, `_city_right`, and `holdout_feed_other_city_rows`, `_city_right` | ours only, the holdout city score by feed, written only when the truth file has the `feed` column (the id of the feed in `public.geofeed_urls`): held-out rows with a city per feed and how many of those are right (the same comparison as `holdout_city_pct`), for the 10 feeds with the most such rows (ties: the smaller id); `other` is all remaining feeds and rows whose feed is not an id, written when its rows are above 0 (the 10 are chosen in each build, so a feed near the cut can have its own key in one build and be in `other` in the next). The rows add up to the rows `holdout_city_pct` is computed over, the right counts to its numerator. They are in the task output and `public.geo_eval.metrics`, not in the MMDB stamp. |
| `layer_<src>_atlas_city_answered`, `_precision_pct`, `_unresolved` | ours only, per `city_source` (the layer that wrote the city, e.g. `70_geofeeds`; characters outside `[a-z0-9]` become `_`; a city without `city_source`, from an older MMDB, is `unknown`): probes answered with a placed city, the share within 50 km, and cities GeoNames could not place (only when above 0) |
| `X_atlas_city_pct` | per probe with coordinates (`atlas_city_probes`): share where `X` names a city whose own `location` is within 50 km of the probe; a record without a city (its coordinates are a country centroid) is a miss |

The references have no holdout scores (`dbip_holdout_country_pct`, `dbip_holdout_city_pct`,
`maxmind_holdout_country_pct`, `maxmind_holdout_city_pct` were removed): vendors ingest the same
geofeeds, so the holdout is not held out from them. Our own `holdout_*` scores stay. Atlas city for ours
depends on placing our city names (see `atlas_city_unresolved`), while a reference uses its own
coordinates; vendors may also use Atlas probe locations. Keys of older runs stay in `public.geo_eval` as they were.

Publish gate: before publishing, the new `atlas_country_pct`, `atlas_city_pct` and `holdout_country_pct`
are compared with the latest row where `published` is true. A country score may fall by at most 2.0
points, `atlas_city_pct` by at most 1.0 (only scores present in both rows). If one fell further,
`publish` fails without retries (`geo.ErrGate`). The city limit is tighter: over about 100 published
builds (21 Nov to 28 Dec 2026) the largest fall between two of them was 0.59. The Atlas city score
needs GeoNames: without it the score is absent and not checked.
An expired optional file can lower the city score by more than the limit. Measured on 2026-12-28 on
the 27 Dec production inputs: without the four M-Lab files (`35-speedtest-site`, `36-mlab`,
`36-same-router`, `speedtest-rtt`; each is skipped after 45 days) 65.93 -> 63.95; without
`37-whois-text` (skipped after 14 days) 65.93 -> 64.30. Such a build is refused: the last published
file stays up, the health check is not pinged, and the error names the missing layers. It stays
refused until the file is renewed, or a run uses `force_publish`.
With no published row there is no baseline and it publishes. A manual run with `{"force_publish": true}` (or `run-geo -force-publish`)
skips the gate, after checking that the drop is real; the forced row becomes the new baseline.
