# ASN workflows: build-asn-data, sync-peeringdb, update-asn-domains

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## From AGENTS.md

- Do not delete rows from `public.asn`; ASNs missing from the source are kept for now.
  `build-asn-data` sets `public.asn.seen_at` for every ASN in the source; readers use it to ignore old rows
  (NULL = not yet seen since the column was added). Since 2026-12-06 an inserted or changed row gets `now()` at once,
  an unchanged row only when its stamp is older than 20 hours (`markSeenEvery`), so with two runs a day every row is
  stamped once a day instead of twice (the second stamp rewrote the whole 138 MB table for nothing; readers only ask
  for the last 7 days; so an ASN gone from the source now drops out of the readers 6 to 7 days after the last run that saw
  it, and a build-asn-data outage empties the readers up to a day sooner). `max(seen_at)`, read from the index `idx_asn_seen_at`, is the table's version for its readers
  (locate's fingerprint, the caches of `build-risk-data` and of locate's announced prefixes): any change moves it.
- `public.asn_geo_pdb` mirrors PeeringDB: `sync-peeringdb` replaces it in one transaction each run, together with
  `public.geo_ix_pdb` (global unicast internet exchange peering LAN prefixes with the exchange's country and city).
  An asn_geo_pdb shrink refuses the whole replace; a geo_ix_pdb shrink or empty result only keeps the old
  geo_ix_pdb rows (`StoreStats.IXKept`) and asn_geo_pdb is still replaced.
- `public.asn_domain` holds the final domain per ASN (`source` = `pdb` or `rdap`); PeeringDB wins over RDAP.
  Domain cleanup rules (registered domain, rejection list) live in `hatchet/domains/clean.go`.
- Workflows that write the ASN tables share the `asn-db` concurrency limit. `sync-geofeeds` writes only `public.geofeed_urls`
  (DDL only through `schema.EnsureGeofeedURLs`, never `schema.Ensure`; its `probe-domains` task only reads
  `public.asn_domain` and `public.asn`) and has its own `geofeeds` limit; `build-geo-data` only reads them and has its own `geo` limit.

## From README.md

### Workflows

Each Postgres table has exactly one writer; the other workflows only read it:

| Table | Written by |
|---|---|
| `public.asn` | `build-asn-data` |
| `public.asn_geo_pdb` | `sync-peeringdb` |
| `public.geo_ix_pdb` | `sync-peeringdb` |
| `public.asn_domain` | `update-asn-domains` |
| `public.geo_eval` | `build-geo-data` |
| `public.network_traces`, `public.traced_networks`, `public.ip_ptr_names`, `public.customer_name_networks`, `public.rdns_geo_layer` | `resolve-ips` |
| `public.rdns_city_rules`, `public.rdns_hoiho_rules`, `public.rdns_hoiho_rejected_domains`, `public.rdns_llm_answers` | `learn-rdns-rules` |
| `public.mlab_hop_names` | `import-mlab` |

The three ASN workflows share one concurrency limit, so only one runs at a time. Every morning (UTC):
`sync-peeringdb` (03:23) → `update-asn-domains` (04:11) → `build-asn-data` (06:03).
ipverse/asn-ip publishes its daily update at about 02:30 UTC, so the 06:03 build has fresh
asn-ip data plus the latest PeeringDB data and domains. `update-asn-domains` and
`build-asn-data` run again 12 hours later (16:11, 18:03). Tasks retry twice.

### `build-asn-data` (`hatchet/asn/`, cron `3 6,18 * * *` UTC)

| Task | Runs after | Does |
|---|---|---|
| `sync-source` | | clones `ipverse/asn-ip` into `/var/lib/openipdata/repos/asn-ip` once, then updates it; when the update fails (a git process killed in an earlier run leaves `.git/shallow.lock`, and every fetch then fails: 2026-12-19) the copy is deleted and cloned again, once (`syncRepo`; a cancelled task keeps the copy; do not start `run-asn` on the VM while the worker builds, it uses the same folder outside the `asn-db` limit); records the commit and date |
| `ingest` | `sync-source` | parses `as/*/aggregated.json` and upserts changed rows into `public.asn` |
| `build-mmdb` | `ingest` | runs `mmdbbuilder asn` on the synced files → `ip2asn-openipdata-<date>.mmdb` |
| `export-sqlite` | `ingest` | writes a fresh `asn.sqlite3` (`asn`, `asn_domain`, `asn_geo_pdb`, `geo_scores`) from Postgres-backed data; `geo_scores` holds the scores of the published `public.geo_eval` rows of the last 60 days for the website's status page (read only, no DDL; a missing or unreadable table leaves it empty). A run with the input `scores_only` (started by `build-geo-data` publish, or `run-asn -scores-only`) skips `sync-source`'s git sync, `ingest` and `build-mmdb`, replaces only `geo_scores` in the newest published local `asn.sqlite3` and publishes only that file, without the `HC_PING_ASN` ping |
| `publish` | `build-mmdb`, `export-sqlite` | runs `mmdbbuilder convert` on the flat MMDB (a failure fails `publish` before anything is uploaded), uploads the converted `openipdata-org-ip2asn-<YYYYMMDD>.mmdb` and the SQLite file to R2 under `<YYYY-MM-DD>/`, replaces `openipdata-org-ip2asn.mmdb` and the SQLite file on the rolling GitHub release, pings `HC_PING_ASN` if set. The flat MMDB is never uploaded |

- Every task checks that the asn-ip checkout is still at the synced commit.
- Outputs land in `/var/lib/openipdata/out/asn/<date>/`; the newest 3 builds are kept.
- Published copies: `r2://<bucket>/<YYYY-MM-DD>/openipdata-org-ip2asn-<YYYYMMDD>.mmdb` and `.../asn.sqlite3`;
  the MMDB is always at `https://github.com/shingrus/openipdata.org/releases/latest/download/openipdata-org-ip2asn.mmdb` and the SQLite file at `.../releases/latest/download/asn-openipdata.sqlite3`.
- Publishing needs `R2` and `GITHUB_TOKEN`; a missing setting fails `sync-source`, before the build, without retries. Manual runs can pass
  `{"skip_publish": true}` (or `run-asn -skip-publish`) to build without uploading.
- Old R2 date folders are removed by a lifecycle rule on the bucket, not by the worker.
- ASNs that disappear from the source are kept in Postgres and in `asn.sqlite3`.
- The exported `asn_domain` has `(asn, domain, source)` and only usable domains (see below).
- In the MMDB, overlapping prefixes of different ASNs resolve like routing: the most specific
  prefix wins, and an identical prefix announced by several ASNs goes to the lowest ASN.
  `mmdbbuilder` writes through a temporary file, so an existing MMDB is never left half written.

### `sync-peeringdb` (`hatchet/pdb/`, cron `23 3 * * *` UTC)

| Task | Runs after | Does |
|---|---|---|
| `download` | | fetches PeeringDB `org` (fields `id,city,country,state,website`), `net`, `fac`, `ix`, `netfac`, `netixlan`, `ixlan`, `ixpfx` fresh into `/var/lib/openipdata/pdb/*.jsonl` |
| `compute-and-store` | `download` | derives one row per ASN and one row per exchange prefix, and replaces `public.asn_geo_pdb` and `public.geo_ix_pdb` in one transaction |

Per ASN, every facility and exchange link is one presence point:

- `country`: most common country among points with a known location, else the org's HQ country
- `city`: most common city within that country, if it holds at least 30% of all located points
- `dominance`: that city's share of all located points
- `domain`: host of the network's website, else the org's website
- `info_scope`, `info_type`: the network's own "scope" (`Global`, `Europe`, ...) and "type" in PeeringDB,
  as given; NULL when empty. `build-geo-data` uses both for the hosting layer.
- `fac_count`, `fac_city`, `fac_country`: facilities only (`netfac`; exchanges do not count here).
  `fac_count` is the number of distinct facilities (0 for none). `fac_city` and `fac_country` are set only
  if ALL of them are in the same city (city names compared case-insensitively after trimming, and together
  with the country); NULL when the facilities are in several cities, when there are none, or when one has
  no city or no 2-letter country. NULL in all three until `sync-peeringdb` has run with these columns.
- `org_city`, `org_country`, `org_state`: the network's PeeringDB organization's own address (`net.org_id`
  to `org`; city with spaces cleaned, country trimmed and upper-cased, state trimmed; NULL when empty or
  the org is unknown), whatever the network type. Not used by the website or the SQLite export (they read
  `city`); `build-geo-data` uses them for the `30-pdb` layer of some network types (geo-layers.md). The
  columns are created by `schema.Ensure` (run by `sync-peeringdb` and `build-asn-data`) and filled by
  `sync-peeringdb`; NULL until it has run with them. `build-geo-data` checks that they exist and never
  creates them (`download` output `pdb_org_columns` is false when they are missing).

`public.geo_ix_pdb` (`prefix` primary key, `ix_id`, `country`, `city`) has one row per internet
exchange peering LAN prefix (`ixpfx` → `ixlan` → `ix`), as masked CIDR text with the exchange's
country and city. Prefixes that are not global unicast (RFC 1918, ULA, link-local, documentation,
shared address space), IPv4 prefixes shorter than /16, IPv6 shorter than /32, rows whose exchange has no
2-letter country, and repeated prefixes (first wins) are left out.

Both tables are replaced in the same transaction. A replace of `public.asn_geo_pdb` is refused (and
nothing changes) if it would shrink the table by more than 10% or leave it empty. If `public.geo_ix_pdb`
would shrink by more than 10% or be empty, it keeps its old rows instead: `asn_geo_pdb` is still replaced,
the task output has `ix_kept` with the reason, and the log has a warning. Needs `PDB_KEY`.

### `update-asn-domains` (`hatchet/domains/`, cron `11 4,16 * * *` UTC)

| Task | Runs after | Does |
|---|---|---|
| `pdb-domains` | | stores the PeeringDB website domain of every ASN that has one (`source = 'pdb'`), replacing RDAP values; ASNs that left PeeringDB go back to RDAP |
| `rdap-domains` | `pdb-domains` | looks up to 3,000 due ASNs in RDAP (`source = 'rdap'`), storing each result immediately |

- Every domain is cut to its registered domain (`wholesale.telekom.com` → `telekom.com`).
- RDAP contacts are tried by role: registrant, administrative, technical, abuse, then others;
  within a contact the vCard URL comes before emails.
- RDAP candidates on the rejection list (free mail providers, internet registries) are skipped.
  PeeringDB websites are never rejected.
- Due for RDAP, most urgent first: ASNs with no row, older rows with a rejected domain, other
  older rows, then RDAP results past their re-check (found: 180 days, not found: 30 days).
- `checked_at` records the last check; "not found" is stored as `domain = NULL`.
