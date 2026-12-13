# resolve-ips: traces, PTR names, sample-names, locate (full text)

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## From AGENTS.md

- `resolve-ips` (cron `7,37 * * * *` UTC (every 30 minutes), tasks `pick-networks` → `trace` → `resolve-names` → `sample-names` → `locate`, own `rdns` limit) reads and deletes rows of
  `public.visitor_ips` (DDL only `schema.EnsureVisitorIPs`: `CREATE TABLE IF NOT EXISTS`, so it never locks the table the websites write; deletes: `trace` removes all but the newest visitor IP
  (`last_seen_at`, then `ip`) of each /24 it just stored traces for, in the transaction that stores them, and `locate` removes every visitor IP of a `located` /24 after its commit; counts only in the outputs),
  `public.generated_rules` (read only; a missing table means no rules; a rule without domains applies to every name) and `public.asn` (only the IPv4 prefixes of `json`, extracted in SQL, kept in memory), and runs
  DDL only for its own tables (`schema.EnsureRDNS`), never `schema.Ensure`. That DDL runs once per workflow run, in the first task
  (`pick-networks`, which the `run-rdns` command also starts with: `connectEnsure`); `trace`, `resolve-names` and `locate` open their connections
  with no DDL (`connect`), because `ALTER TABLE ... IF NOT EXISTS` takes an ACCESS EXCLUSIVE lock even when the column exists, and `build-geo-data` reads `public.rdns_geo_layer`. IPv4 only, global unicast only. Visitor IPs and every
  traced IP stay in Postgres and in the batch file under `/var/lib/openipdata/rdns/`: never in Hatchet task inputs, outputs, log
  lines or returned errors (tasks report counts; errors that could quote an IP are replaced by `dbError` or `scrubIPs`).
  `pick-networks` writes the batch file that `trace` reads. `public.network_traces.candidates` (`inet[]`, added by `schema.EnsureRDNS`) holds the candidates of a trace (the target, then the last quarter of the
  public hops, closest first): `trace` stores them with the path, and `locate` reads only `prefix`, `target_kind`, `target` and `candidates`, never `hops` or `hop_ips`; `resolve-names` reads the same plus `hop_ips`, never `hops`
  (`public.network_traces.hop_ips`, `inet[]`, added by `schema.EnsureRDNS`: every public answering hop of the path, target left out, each IP once; `trace` stores it, rows with NULL are filled once from `hops` at the start of `resolve-names` only; the stat `reached_asn` is "a tail hop candidate, not the target itself, is in the target's ASN"). Rows written before the column existed (NULL) are filled once from `hops`
  in chunks at the start of `resolve-names` (and of a `locate` that rebuilds). `resolve-names` names the candidates and every public hop (`hop_ips`) of the newest trace per prefix and kind of the last 7 days, never replacing an `ok`/`not_found` name by an `error`; `locate` reads only the names of its candidates. `locate` replaces `public.rdns_geo_layer` in one transaction and
  refuses a shrink of more than 10% of the sticky rows (traced rows with method `rdns_rule`, which a legacy rule located) when the table had any (`ErrShrink`; `force_replace` overrides). Candidate traced rows and all wide rows are volatile: recomputed every rebuild and re-learned rules change them daily, so they are not guarded; `previous_volatile` and `stored_volatile` in the output report their counts before and after. `locate` is skipped (`skipped` in its output, table untouched) when a fingerprint of its inputs
  (count and newest timestamp of the traces of the 180-day window, of the usable `ip_ptr_names` and of the current ASNs, and hashes of `generated_rules`, `rdns_city_rules` and `rdns_hoiho_rules` content/version/status, all computed in SQL)
  equals the one saved after the last rebuild and that rebuild is less than 24 hours old (output `skipped`, `skip_reason` `unchanged`); it also skips when the fingerprint differs but the rules part (`generated_rules`, `rdns_city_rules` and `rdns_hoiho_rules`, `parts[2]` of `inputsSummary`) is the one of the last rebuild and that rebuild is less than 6 hours old (`locateMinInterval`, `skip_reason` `recent`), so new traces, names, ASN data, customer samples or a new MMDB wait for the next rebuild, at most 6 hours, while a rule change still rebuilds at once; a rebuild that did not read the MMDB R2 offered (a saved copy, another copy or none) saves no rules part (`rebuiltState`), so the next run rebuilds and tries R2 again as before; the visitor IPs of located /24s are deleted on EVERY run, also a skipped one (`visitors_cut`), never only after a rebuild; the fingerprint, the rules part and the rebuild time are in `/var/lib/openipdata/rdns/locate-state.json`
  (`.tmp` plus rename, written only after a committed rebuild; losing it only costs a rebuild; a file without the rules part, written before this rule, never gets the 6-hour skip and is rewritten by the next rebuild). `force_replace` always rebuilds.
  **MMDB hop fallback**: `locate` reads its own copy of our published ip2geo MMDB from the private R2 bucket (`Pipeline.R2`, the `R2` env setting), never `build-geo-data`'s files on the VM: it
  stats today's (UTC) dated key `<YYYY-MM-DD>/openipdata-org-ip2geo-<YYYYMMDD>.mmdb` (the published GeoLite2-City layout file; since 2026-11-21 the old flat `ip2geo-openipdata-<YYYYMMDD>.mmdb` is no longer put there; a saved copy written before may still be a flat file and keeps working, because `lookup` and `gaps` read both layouts), else yesterday's, keeps the object as `/var/lib/openipdata/rdns/ip2geo.mmdb` with its ETag in `ip2geo.mmdb.etag`, and downloads it
  (`publish.R2.DownloadIfChanged`) only when the ETag differs and only when `locate` rebuilds. The ETag of the MMDB that is read (or `none`) is part of the fingerprint, so a new MMDB triggers a rebuild.
  An R2 outage must not change the rows (a rebuild without the MMDB votes could hit `ErrShrink`): when R2 cannot be used (no R2 setting, a Stat error, no object for both days, or a failed download) the saved copy is
  read instead if `ip2geo.mmdb` has its ETag beside it, and that saved ETag is in the fingerprint (`mmdb: saved copy` and `mmdb_reason` in the output, a logged warning; after a failed download the fingerprint names the saved copy,
  so the next run tries R2 again). Only with no usable saved copy, or when `mmdbbuilder lookup` exits non-zero on it (the copy and its ETag are then deleted), is the fallback skipped (`mmdb: skipped`, fingerprint `none`
  so the next run tries again); `locate` still succeeds.
  A /24 that no trace of gets a rule match casts ONE wide vote (never a traced row) for the city of the first router hop (never the target itself; traces by kind order, hops closest first, same-ASN hops first,
  as `matchTrace` tries them) that has a city in the MMDB; no origin ASN, no vote. Rule votes and MMDB votes count the same. `locate` writes the hop IPs (only those of no-match /24s, plus the winning
  router of rule-matched /24s for the agreement counts `mmdb_compared`/`mmdb_agreed`) to `rdns/mmdb-hops.txt`, runs `mmdbbuilder lookup -db <mmdb> -in <ips> -out <tsv>` (`ip<TAB>country<TAB>city`, only IPs with a city;
  invalid lines are skipped and counted on stderr, never echoed) and removes both files; the core `locate()` stays pure and gets the hop-to-city map. `public.rdns_geo_layer.method` is `rdns_rule` for traced rows a legacy rule found, `candidate_rule` for traced rows a learned candidate found (and for a wide row only candidates and MMDB hops voted for, with `candidate_votes`), and
  `rdns_rule` for a wide row that at least one legacy rule voted for, `mmdb_hop` for a wide row of MMDB votes only; wide rows also hold `rule_votes` and `mmdb_votes` for their city (the columns are added by `schema.EnsureRDNS`).
  `build-geo-data` reads prefix, country and city by scope and ignores these columns.
  **`sample-names`** (after `resolve-names`; `locate` has it as a parent; 30 minute timeout; customer PTR names in the gap; DDL in `schema.EnsureRDNS`) samples the gap: the IPv4 /24s that our published ip2geo MMDB gives a country but no city (about 69% of IPv4).
  It gets the MMDB the way `locate` does (one shared code path, `useMMDB`: stat R2, ETag, saved copy) and runs `mmdbbuilder gaps` on it only when the ETag of the MMDB it reads differs from the one saved beside `gaps.txt` (both in the rdns dir);
  with no usable MMDB, or a failing `mmdbbuilder gaps`, it reports `skipped: <reason>` and succeeds. A run less than 25 minutes after `last_run` does nothing (`skipped: recent`), so chained runs sample at most once per 30 minutes.
  The order is a fixed walk over all 2^24 /24 indexes, `(i*0x9E3779 + 0x5A5A5B) mod 2^24` (a bijection); the cursor, `cycle_started` and `last_run` are in `sample-state.json` in the rdns dir (`.tmp` plus rename; losing it restarts the cycle from 0, which only samples some /24s again early).
  Each run walks from the cursor (at most 100,000 steps), takes the indexes that are in the gap list (binary search over the runs; a /24 whose `.1` is not public is dropped; a /24 the done file marks is passed) until it has its share of the `sampleNetworks` = 8000 of a run (what the near lane, below, did not take: 2000 to 8000), takes the `.1` and two distinct random hosts from `.2` to `.254` of each (never `.0` or `.255`), and looks them up with the `resolve-names` resolver
  (`ptrResolver`: system resolver, or the local `PTR_RESOLVER` when set, then DoH; `resolveAll`; its lookups only: `ip_ptr_names`, `storeNames` and `freshNames` are not used, so `resolve-names` is not affected), 160 /24s at a time. Only a /24 with at least one `ok` name is recorded, in `public.customer_name_networks`
  (`prefix` cidr key, `country` of the gap run, `hosts` inet[] = the hosts with a name, `names` text[] = their PTR names in the same order, `sampled_at`); a /24 with no name gets no row. The cursor moves only past batches that were recorded; a soft budget of 25 minutes ends the lookups cleanly
  (`stopped: time`, the unfinished batch is drawn again later). When the walk passes 2^24 the cycle is done; the next starts `cycle_started` + 180 days, until then the task reports `skipped: cycle done`. Rows older than 200 days are deleted (the window of `locate` and the learner is the same 200 days, longer than a cycle, so a /24 stays until its resample).
  **Near lane** (2026-11-27; `rdns/near.go`): only 2.7% of sampled /24s give a `named` row, but the rows cluster: /16 blocks that already hold a named row caught 79% of the later rows and gave 15 times more rows per lookup. So each run first samples around the named rows, inside the same total of `sampleNetworks` /24s: `loadNamed` reads the /24s of `public.rdns_geo_layer` with `scope = 'named'` (read only, no DDL; a missing table means none), `nearPick` takes the named /24s themselves again first (a /24 that got a city is no longer in the gap list, so the walk never sees it and, without this, its `customer_name_networks` row would be pruned at 200 days and the city lost), then the gap /24s of the /16 blocks that hold a named row, each group in walk order (`walkPos`, the inverse of `walkAt`), at most `nearNetworks` = 6000 per run; the walk takes the rest (at least 2000). **Faster sampling** (2026-12-04): the totals were 2000 and 1500 until then. A run of 2000 /24s (6000 lookups) took about 3.7 of its 25 budget minutes, the lane had about 616,000 candidates in 5,464 /16 blocks, and the walk got only 500 /24s a run (about 24,000 a day, about 1.4 years for one pass over 12.4M gap /24s). Four times the totals keep the lookup rate per second the same (`resolveWorkers` = 32) and make a run about 15 minutes; the walk then needs at most about 130 days per pass, inside the 180-day cycle. Lane batches run before walk batches, the same `sampleBatch` of 160; a budget stop in the lane ends the run before any walk batch and leaves the cursor where it was (`sampleInBatches`). After each recorded batch the state file is saved first (a lane batch saves it with the cursor unmoved, so the start of a new cycle is on disk) and then the done file, which belongs to the cycle the state names. Known limits, accepted: after the walk ends no lane work is done until the next cycle, and a new done set also marks /24s that were not in the gap when the walk passed them. The done file `sample-done.bits` in the rdns dir (8 bytes big-endian `cycle_started` in Unix nanoseconds, then 2^24 bits = 2 MiB, one per /24 index: sampled in this cycle; `.tmp` plus rename, 0640, written after every recorded batch) keeps the lane and the walk from repeating a /24 within a cycle (`walkGap` skips a done index but the cursor still passes it). A missing file, another length or another cycle gives a new set with the /24s of the walk positions below the cursor marked; losing it only costs some repeated lookups. The "recent" and "cycle done" skips come first and do no lane work.
  A DNS problem never fails the task: only a database error (`dbError`) and cancellation do. The output has counts only (`gaps`, `steps`, `picked` (the walk's), `near_blocks`, `near_candidates` (before the cut), `near_picked`, `queried`, `ok`, `not_found`, `errors`, `doh`, `networks`, `named_networks`, `pruned`, `cycle_done`, `stopped`, `mmdb`, `mmdb_reason`, `gaps_built`, `skipped`).
  `locate` reads `customer_name_networks` rows of the last 200 days (since 2026-12-13 mostly from its saved file: see "Saved customer names" below; the full read is) directly (prefix, country, hosts and names; no join; a missing table means none) in keyset pages of `customerPageRows` = 20000 /24s on the primary key (`ORDER BY c.prefix`, qualified, because a bare `prefix` would sort the `prefix::text` output column as text), with one cutoff time for all pages, no unnest and no server-side sort of all names; the hosts are paired with their names and sorted by address in Go (2026-12-06: the one statement that unnested and sorted everything hit the server statement timeout at about 949,000 /24s and 2.68 million names, and the table grows by about 200,000 /24s a day) and tries, per name, the legacy `generated_rules` and then the candidate rules of `rdns_city_rules` (ranks in order), as for target names; a /24 gets the city with
  most of its names (a tie gives none) when the city's country is the row's `country`, as a row of the NEW scope `named` in `public.rdns_geo_layer` (`router_ip` = the first host that gave the winning city, a legacy match preferred, `router_ptr`, `rule_name` and `method` (`rdns_rule` or `candidate_rule`) as for traced rows, `same_asn` NULL). Named rows are volatile:
  recomputed every rebuild, never carried, not sticky (not in `isSticky`, so not in the shrink guard), never marking `traced_networks` located (`markLocatedSQL` reads the `traced` scope only), never casting a wide vote, and ignored by `readTracedRows` and by the refresh and retry reads of `resolve-names` (all select `scope = 'traced'`);
  the output counts them apart (`named`, `previous_named`, `stored_named`, `named_ties`, `named_foreign`, and `customer_*`), and `previous_volatile`/`stored_volatile` stay candidate and wide rows. The fingerprint holds the UTC day of the newest `sampled_at` of those rows, so new samples cause at most one extra rebuild a day (a rule change still rebuilds at once).
  `build-geo-data` writes the scope as the optional layer `67-rdns-names` (`-same-country`). A US row gets the region `US-<state>` when its `router_ptr` writes one state next to the city (`ipdata.USStateInName`, `hatchet/ipdata/usstate.go`; `rdnsRow` in `hatchet/geo/rdns.go`). The name is read on the labels before the registered domain (the last two labels), in two ways: a CLLI-like token of 6 or 8 letters (4 letters of the city in order, the city's first letter first, then a state code or DC; a token that is the city's whole name, `austin`, is a word, not a code); the city or its first 4 or more letters as the last token of a label, when the next label is exactly a state code (`burlington.vt`, `xe-0-burl.vt`). Exactly one distinct state gives the region; none, or two different ones, gives none. Only these forms occur in the measured names; a state code in the city's own label (`dallas-ar1`) is not read, because a two-letter token there is often a router role (`ar`, `co`, `ne`). The first version (2026-12-09) read only a 6-letter code and only for AT&T and Verizon customer names (`.sbcglobal.net`, `.swbell.net`, `.pacbell.net`, `.bellsouth.net`, `.ameritech.net`, `.fios.verizon.net`); the rule now applies to every domain of the named scope. Measured 2026-12-13 on the 7 Dec 2026 bench layers (probe /24s only): the all-domains rule gives 106 rows a region where the first version gave 98 (the 8 others: `frontiernet.net` 6, `comporium.net` 1, `sdnet.net` 1), and no RIPE Atlas probe changes (+0 / -0). The traced scope (`65-rdns`) gets no state (not measured), and `36-same-router` none either. Before, no row carried a region (235,330 US rows on 7 Dec), so the builder placed the name in the most populous namesake (`mssnks` Mission TX, `fyvlar` Fayetteville NC, `gnvlsc` Greenville NC). Measured on the 7 Dec layers with the real builder for the first version, the region set on the 100 probe /24s with such a name: RIPE Atlas +3 right, -0 lost (Mission KS, Fayetteville AR, Greenville SC), nothing else changed; between 13,000 and 32,000 US rows have a city name whose second-largest namesake in another state is at least half or a quarter as big. Other scopes and rows whose name gives no single state are written as before. `learn-rdns-rules` (`readDomainNames`, so `propose-codes` too) also reads the names of those rows (last 200 days, no DDL, a missing table means none), with the row's `country`, which `loadRouterCountries` does not overwrite (it only fills names with no country);
  at most `customerNamesPerDomain` = 5000 per registered domain stay (the smallest FNV-1a hash of the IP, kept in a bounded heap, so the set is stable); router names are not capped and win over a customer row for the same IP. `readDomainNames` also reads the `ok` names of `public.mlab_hop_names` (see `import-mlab`; no DDL, a missing table means none) as ROUTER names with no country (`loadRouterCountries` fills it), at most `mlabNamesPerDomain` = 5000 per registered domain with the same smallest-hash selection (`collectCustomer`); the order is traces, then hop names, then customer names, so a traced name wins over a hop name and a hop name over a customer name for the same IP. The learner and the pattern redaction (`llmpatterns.go`) are unchanged.
  **Schedule** (`public.traced_networks`, one row per traced /24, `resolve-ips` the only writer, created by `schema.EnsureRDNS`; pure rules in `rdns/schedule.go`): `status` is `silent` (no hop answered in the /24's new traces),
  `unmatched` (hops answered, no city) or `located`; `attempts` counts consecutive traces with the same non-located status; `next_trace_at` NULL means "only when a visitor comes again". Silent: next trace after 7 days, at most 3 attempts, then NULL.
  Unmatched: after attempt 1, 2, 3 wait 7, 20, 60 days, then NULL. NULL rows are traced again only when a visitor of the /24 has `last_seen_at` newer than `last_traced_at` and that trace is at least 60 days old (attempts restart).
  Located: recheck 150 days after the last trace, whatever the visitors do; a recheck keeps the old city unless it finds one. `trace` writes silent/provisional `unmatched` (a located /24 stays located) in the transaction that stores the traces;
  `locate` makes the /24s of its traced rows `located` in the transaction that replaces the layer. `pick-networks` (limit 1000, `PickOutput.Limit`) picks, in this order: /24s with no row and a visitor seen in the last 30 days (most visitors first),
  then rows with `next_trace_at <= now()` (oldest first), then visitor-revived NULL rows (oldest trace first). Targets: newest visitor IP (if the /24 has one; it is optional in the batch file), `.1` and a random host. The first `pick-networks` after the table
  was added (table empty) backfills it from `network_traces` and `rdns_geo_layer` (located if the layer has a traced row, else unmatched/silent from the newest traces, attempts 1). `trace` also deletes `network_traces` rows older than 200 days and
  `traced_networks` rows that are not located, have no `next_trace_at` and were last traced more than 200 days ago, and reports `path_compared`/`path_changed` (the two newest traces per prefix and kind, candidates without the target; counts only).
  **Located /24s stay**: `locate` only uses the newest round of traces of a /24 (those within an hour of its newest), keeps every traced row of the current layer that a legacy rule found (never a `candidate_rule` row) whose /24 no trace located in this rebuild (same columns, same `located_at`) and
  counts it as a rule vote for its announced prefix (a carried /24 casts no other vote); a row located by a trace gets that trace's time as `located_at`. The shrink guard counts the carried rows (they are sticky). `resolve-names` also looks up again up to 500
  answers per run older than 30 days that belong to located /24s (legacy traced rows only, never `candidate_rule` rows: routers of traced rows, candidates of their newest traces), oldest first (`refreshed`), with the same no-overwrite-on-error rule. Every lookup sets `public.ip_ptr_names.tried_at` (an error that does not overwrite a stored `ok`/`not_found` row moves only `tried_at`); the refresh skips IPs tried in the last 7 days, so failing names cannot hold its slots. Freshness for the normal lookups stays on `resolved_at`. `public.ip_ptr_names.error_count` (added by `schema.EnsureRDNS`) counts failed lookups in a row (each error adds one, also when it only moves `tried_at` on a stored `ok`/`not_found` row; `ok`/`not_found` reset it to 0): an IP whose last lookup failed is not looked up again until `tried_at` plus 1 day (1 error), 2 days (2) or 7 days (3 or more); an old `error` row with NULL count is a first failure. The refresh uses the same wait, and a bounded retry pass looks up due failures that no trace of the last 7 days names any more but a 180-day trace candidate or a carried traced router still does. `resolve-names` reports `errors`, `errors_timeout`, `errors_servfail`, `errors_other` (kind of the final answer after the DoH fallback), `backed_off` and `retried`, counts only.
  When a Hatchet run picked its full limit and `trace` stored traces, its successful `locate` task starts a new `resolve-ips` run (not a child; `chained` in the output; the `rdns` limit queues it behind the current run); never from `run-rdns`.

## From README.md

### Customer names in the gap (`sample-names`)

About 69% of IPv4 has a country but no city (the gap). The PTR names of customer addresses often carry
the customer's own city (`...nycmny.fios.verizon.net`). The task `sample-names` (after `resolve-names`,
before `locate`) takes the current published ip2geo MMDB the way `locate` does (R2, ETag, saved copy) and runs
`mmdbbuilder gaps` on it when its ETag changed (`gaps.txt` and its ETag in the rdns dir). It walks a fixed shuffled
order of all 2^24 /24 indexes from a saved cursor (`sample-state.json`), takes the next /24s that are in the gap (up to 6000 of the 8000 of a run
first come from the near lane: the /24s that already have a `named` row and the gap /24s of their /16 blocks, which
`sample-done.bits` keeps from being sampled twice in a cycle),
resolves the `.1` and two random hosts of each with the `resolve-names` resolver (nothing goes to `public.ip_ptr_names`)
and records the /24s that have at least one name in `public.customer_name_networks` (`prefix`, `country`, `hosts` and
`names` of the hosts with a name, `sampled_at`). A run less than 25 minutes after the last does nothing; after one
pass over all indexes it waits until 180 days after the pass began. Rows older than 200 days are deleted. A DNS
problem never fails the task; with no usable MMDB it reports `skipped`.
`mmdbbuilder gaps` counts a /24 whose city comes from `25-bgp`, `30-pdb`, `35-rdns-wide`, `35-speedtest-site`, `36-mlab`, `36-same-router`, `37-whois-arin`, `37-whois-text` or `39-github-geofeeds` as no city too (like the twelve guesses `81-org-city`, `80-asn-main`, `82-asn-likely`, `84-asn-near`, `85-asn-half`, `85-holder-city`, `86-country-main`, `87-rtt-network`, `87-rtt-country`, `88-asn-far`, `89-asn-anywhere`, `89-country-near`), so customer names keep being sampled there.
`learn-rdns-rules` (and so `propose-codes`) also reads those names (at most 5000 per registered domain, the
smallest hash of the IP; router names win) with the country of the row. It also reads the ok names of the M-Lab router
hops in `public.mlab_hop_names` (at most 5000 per registered domain, the same smallest-hash rule; no country yet, so the
announced prefix gives it as for other routers; a traced name of the same IP wins, and a hop name wins over a customer name). `locate` tries the legacy rules, then the
candidate rules, on those names: a /24 gets the city most of its names decode to (a tie gives none; the city's
country must be the row's) as a row of scope `named` in `public.rdns_geo_layer`, which `build-geo-data` writes as
layer `67-rdns-names` (same-country). Named rows are recomputed every rebuild: never sticky, carried, counted by the
shrink guard (they show in `previous_named`/`stored_named`), voting for a wide row, or marking a /24 located. The
`locate` fingerprint holds only the UTC day of the newest sample.

`locate` skips its rebuild (output `skipped` with `skip_reason`) when the fingerprint of its inputs equals the one of the
last rebuild and that is less than 24 hours old (`unchanged`), or when the fingerprint differs but the rules (the
legacy `public.generated_rules`, the candidate `public.rdns_city_rules` and the Hoiho `public.rdns_hoiho_rules`) are those of the last rebuild and that
rebuild is less than 6 hours old (`recent`). So new traces, names, ASN data, customer samples or a new MMDB wait for the
next rebuild, at most 6 hours, and a rule change still rebuilds at once; `force_replace` always rebuilds. A rebuild that
could not read the MMDB R2 offered is followed by a rebuild at the next run (it tries R2 again), and the visitor IPs of
located /24s are deleted on every run, also a skipped one. The state file
`locate-state.json` keeps the rules part too; one written before that rule has none, so the first run after the change
rebuilds once.

### PTR failures in `resolve-ips`

`resolve-names` looks up every public answering hop of the newest traces, not only the candidates;
`trace` stores them in `network_traces.hop_ips` (older rows are filled once from `hops`), so no run reads
the full path. `locate` matching still uses the candidates.

Consecutive failed lookups wait 1 day, then 2 days, then 7 days between attempts. Success or
`not_found` resets the counter; errors preserve any stored successful answer. Each run reports
`errors_timeout`, `errors_servfail` and `errors_other` from the final resolver attempt, plus
`backed_off` skips. A bounded retry pass (up to 500 IPs per run, oldest attempt first) keeps due
failures retrying after the normal 7-day trace window while their candidates remain relevant
within 180 days or are routers of carried traced rows. Located-name refreshes use the same backoff.

### Database IO (2026-12-06)

Supabase warned that the project was using up its disk-IO budget. `pg_stat_statements` (about 3 weeks, 1,161
`resolve-ips` runs) put these reads first: the retry of failed names (74 GB read + 6.8 GB temp), the 7-day trace read of
`resolve-names` (15.6 GB + 40.7 GB temp: the window sort carried `candidates` and `hop_ips` and spilled), locate's
`count(*)` over `public.asn` (61 GB), the named rows of `sample-names` (22 GB), the announced prefixes of locate (about
95 MB per rebuild). Changes, each giving the same rows for the same data:

- **Trace reads** (`buildTracesQuery`): the window step sorts only `(prefix, target_kind, traced_at)`; `target`,
  `candidates` and `hop_ips` are fetched for the winners by the primary key (LATERAL with `OFFSET 0` fences;
  `traced_at + interval '0'` keeps the planner on the primary key instead of `network_traces_traced_at_idx`). Measured
  locally (Postgres 17, `work_mem` 4 MB, about 210k traces with 10 candidates and 15 hops each): temp written 115 MB → 0
  for the 7-day read with hops, 17 MB → 0 for locate's 180-day read. An integration test compares the rows with the old
  SQL for both windows, with and without hops.
- **Retry of failed names** (`retryFailedIPs`): reads the due failures in pages of 2,000 (`retryDueFirst`, then
  `retryDueNext` with a keyset cursor on the last try and the address, two statements so the cursor is always an index
  bound; the names of this run left out), then asks for each page which IPs are still a
  candidate of the newest trace of its (prefix, target kind) in the 180-day window (GIN index
  `network_traces_candidates_idx`; "no newer trace of the key" equals DISTINCT ON within the window) or the router of a
  traced row (partial index `rdns_geo_layer_traced_router_idx`). Locally: 157 MB temp + 108 MB of heap → about 15k
  buffers and 66 ms per page. The limit now counts only public IPs (the old query cut before the `PublicV4` filter).
  An integration test compares with the old SQL over many limits and page sizes.
- **Locate's fingerprint** reads only `max(seen_at)` of `public.asn` from its index (see asn.md: build-asn-data now stamps
  every row at least once a day and changed rows at once). An ASN that leaves the 7-day window is noticed at the next
  stamp, within a day.
- **Announced prefixes** (`loadOriginCached`, `originFor`): the origin table stays in the worker process under the key
  `max(seen_at)` of `public.asn` plus the UTC day; a hit logs "locate: announced prefixes from memory".
- **Named rows of `sample-names`** (`loadNamedCached`): the map stays in the worker process under the `rebuilt_at` of
  `locate-state.json` (only locate replaces `rdns_geo_layer` and writes that state after its commit); output
  `named_cached`. No state means a read as before. locate now writes its state right after every committed replace,
  before the deletion of visitor IPs, also when its fingerprint could not be read (then with an empty fingerprint,
  which never skips). Only if the file write itself fails does the map stay old until the next rebuild writes one.
- The three new indexes (`idx_asn_seen_at`, `network_traces_candidates_idx`, `rdns_geo_layer_traced_router_idx`) are built
  with `SET LOCAL statement_timeout = 0; SET LOCAL lock_timeout = '2min'` in the same Exec (`schema.noTimeout`), so their
  first build is not cancelled by the role's statement timeout while a wait for the lock stays bounded; the session keeps
  its settings. The GIN build runs in pick-networks (10-minute task timeout).
- Known costs: `idx_asn_seen_at` makes the daily stamp of `public.asn` a non-HOT update (every row writes into all 7
  indexes once a day, against two mostly HOT full rewrites before); due failures that no trace names any more stay due
  until they are pruned (200 days), and every retry pass pages through them (index probes only).
- Caches live in the process (a new Pipeline is built for every run); a deploy restarts the worker and empties them.
  A failed key query or read is never stored and never fails the run.

### Saved customer names (2026-12-13)

`locate` rebuilt `rdns_geo_layer` by reading every row of `public.customer_name_networks` of the last 200 days: 1,843,696
/24s with 5,211,611 names on 2026-12-13, growing by a few hundred thousand /24s a day. The rebuild took 16 minutes on 7 Dec
and over 30 minutes on 13 Dec, which is the execution timeout of the task. Hatchet then started it again while the timed-out
attempt kept reading, so one rebuild became three full reads and the database's disk IO budget ran out.

- **The file** (`customer-names.gob.gz` in the rdns dir, `customercache.go`; only `locate` reads or writes it): a gzip
  stream (`gzip.BestSpeed`) of gob values, a header (magic, version, row count, `ReadUntil`, `FullReadAt`) and one value per
  /24 with at least one name (prefix, country, the named hosts with their names, `sampled_at`; hosts without a name are
  not kept, they never reach `locateNamed`). Written through a temporary file in the same dir and a rename (a temporary file left by a
  killed run is removed after 6 hours), after every successful read, before `locate` goes on. It is a copy of the table
  and losing it costs one full read. A missing file, another version, or any read or decode error (damaged, truncated, a
  row count that does not match) means no file: `locate` makes a full read and replaces it; the task never fails because of
  the file, and a failed write is logged and ignored.
- **Incremental read**: the cutoff is taken once (`customerCutoffQuery`); the rows with `sampled_at` after `ReadUntil` minus
  1 hour (`customerOverlap`: a row committed late is still found; a row read twice is merged twice, which changes
  nothing) are read in keyset pages of `customerPageRows` ordered by `(sampled_at, prefix)` (`customerSincePageFirst`,
  `customerSincePageNext`, a range of `customer_name_networks_sampled_at_idx`). A row read replaces the saved row of its prefix;
  a /24 sampled again with no name at all removes it. Then every saved row with `sampled_at` at or before the cutoff is dropped (the
  table's own prune deletes them; nothing else deletes rows). `ReadUntil` is the largest `sampled_at` read so far, but never later than the time the read started (a read can take longer than the overlap, and a row sampled while it ran may lie behind the page already read).
- **Full read** (`readCustomerFull`, the pages on the primary key as before, now also reading `sampled_at`): when there is
  no usable file, or the last full read (`FullReadAt`) is 7 days old (`customerFullReadEvery`; a safety net against anything the
  incremental read could miss). The result is the same either way: `[]customerNet` by prefix address with the names by host
  address, only /24s with a name (tests compare the two on the same table state).
- **A failed full read keeps its progress** (`fullCustomerRead`, `savePartial`): the pages of the full read are read after a cursor (the prefix of the last row
  given, `customerSource.full(..., after, ...)`), and when it fails (a statement timeout, a database error, a cancelled context) the rows read so far
  go to `customer-names.partial.gob.gz` next to the main file (same row format and the same write through a temporary file and a rename, but its own
  magic, so neither file is ever read as the other; header with `Cursor`, the prefix of the last row, and `StartedAt`, when the FIRST attempt
  started; nothing is saved when there is no /24 with a name or the rows are not strictly increasing by prefix; a failed write is logged and
  ignored). The next full read continues after the cursor when the partial file is usable: readable, `StartedAt` less than 24 hours
  (`customerPartialMaxAge`) old and not in the future, rows strictly increasing, cursor equal to the last row's prefix. Anything else is removed and
  the read starts from the beginning. When a continued read is complete it also runs the incremental read from one hour before the
  first start, so the rows sampled again between the attempts are current in this very result, and `ReadUntil` is never later than that first
  start. Then the main file is written (`FullReadAt` = now) and the partial file removed (kept if the main write failed). If that
  incremental read fails, the error is returned and the partial file stays. Without this a database too slow for the whole table in one attempt would
  start again at page 1 for ever. Output `customer_resumed` (/24s taken from the partial file), and the log line says `continued after <n> /24s of an earlier attempt`.
- **The weekly full read does not throw a usable file away**: when the full read is due only because the saved file is old (or has no or a future read time), the file is
  read again if the full read fails (not held during it, for memory), the partial file is saved as above, `locate: customer names: the full read failed, using the saved
  file` is logged, and the normal incremental read is made from the file with `FullReadAt` unchanged (output `customer_full_read` false), so the next rebuild
  tries the full read again and continues it. Only when that incremental read fails too is the error returned. With no usable file the full read's error is returned (after
  the partial file is saved) and no main file is written. A `FullReadAt` in the future has its own reason, `the saved file has a read time in the future`.
- **Progress lines**: a full read logs one line at its start (`full read starts from the beginning` or `continues after <n> /24s of an earlier attempt`), and the
  page loops of both reads (`pgCustomerSource.log`, `outputs.Pace` with `outputs.ProgressEvery`) at most one line a minute with the rows read so far; counts
  only, never a prefix, an IP or a name.
- **Memory**: the rows live in ONE slice sorted by prefix (`customerCache.Rows`, `sampled_at` as Unix microseconds): a full read appends the
  pages (they come in primary-key order; if they do not, the slice is sorted and deduplicated, the last row read of a prefix winning), the file is
  read and written in order (a file not strictly increasing by prefix is "no file"), and the incremental read merges the few rows read in one pass
  (replace, remove, drop at the cutoff in place; new prefixes inserted from the back). The result is built once and the cache lets go of its rows
  before `locate` goes on. Measured on a throwaway local Postgres 17 with 1.9 million synthetic /24s of 3 names each (peak resident memory of the test
  process): old `readCustomerNets` 1.30 GB; this code 1.41 GB for an incremental read and 1.69 GB for a full read (the first version, with a map and copies for sorting, took 2.07 and 2.26 GB). The file was 52 MB.
- **Pages read, same table**: a page of 20,000 rows is about 800 buffers either way (the incremental page is a range of the `sampled_at` index with an incremental sort on the prefix). A rebuild 6 hours after the last one read 35,480 rows (30,000 new and the overlap hour) instead of 1.9 million, about 50 times fewer pages. Times on an idle local disk say nothing about the production server.
- **What the incremental read can miss**: a row whose `sampled_at` is more than one hour older than the newest row already read, at the time it is committed,
  waits for the weekly full read; `sample-names` sets `sampled_at = now()` in short batches, so this does not happen in normal work.
- **Output and log**: `customer_read` (rows read from Postgres in this rebuild, also those without a name) and
  `customer_full_read`; one log line with counts only, `locate: customer names: <n> /24s (<k> read from Postgres, the others from the
  saved file)` or `(full read: no saved file | the saved file is older than 7 days | the saved file could not be read | the saved file has no read time | the saved file has a read time in the future)`, with `; continued after <n> /24s of an earlier attempt` after a continued read.
- **Execution timeout of `locate`: 2 hours** (was 30 minutes): the first rebuild after the change, and one rebuild a week, read the whole table.
- Not measured here (no database): the incremental read's time and IO on the production table; the first deployed run
  gives the full-read number, the next ones the incremental one (`customer_read`).

