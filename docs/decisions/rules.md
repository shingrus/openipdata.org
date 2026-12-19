# General rules and agent workflow (full text)

Moved here from `AGENTS.md` and the READMEs on 2026-12-03, unchanged apart from headings. Where older and newer text disagree, the text itself says which wins ("it overrides ..."); the short current rules are in `AGENTS.md`.

## From AGENTS.md

- How agents work on this repo (agreed 2026-11-15, it replaces the older one-line rule):
  - Roles: the coordinating agent (the strongest model) agrees the design with the owner, writes the briefs, reviews every diff, runs the tests and checks the result itself; a faster, lower-cost subagent writes the code; a SEPARATE reviewer agent with a fresh context is used for risky changes only (anything under `infra/`, anything that touches visitor data, large changes). A fix of a few lines may be made directly. The cheapest model is for searches only.
  - One working copy per session: when another session may be editing this repo, work in your own git worktree and branch. Never mix the uncommitted work of two sessions in one folder; if it happened, commit your part alone (by hunk or from a temporary worktree, with the tests run on that part) and say which files you left out.
  - Server setup is tested before it reaches the owner: a change under `infra/` is run once in a throwaway Ubuntu 24.04 container first (the init script as far as a container allows, `nginx -t`, `knotc conf-check`, `bash -n`, `shellcheck`). Say exactly what could not be exercised (systemd units, the firewall) and give the commands to check it on the VM.
  - Follow the reference: for anything visual, or anything the owner asks to repeat from another site, read the design mockup or the reference first and copy what it does; list every difference and get the owner's yes before building it. When a request can be read two ways, ask one question first. Do not invent.
  - Nothing is committed, pushed or deployed, and nothing is done on a VM, without the owner's explicit word for that change.
- Keep instructions and startup commands in `site/README.md`. Respect pre-existing uncommitted worker changes when working on the website.
- Use Hatchet's current terms: workflow, task, worker, run. Do not use "job" or "step".
- Keep it simple: read env vars directly in `main.go`; no config packages or frameworks.
- Use the standard library where possible (e.g. `encoding/json`).
- Postgres is the source of truth; the VM only keeps caches and the last few builds.
- Output files (MMDB, SQLite) are rebuilt from scratch each run and written via a `.tmp` file plus rename.
- One writer per table; every other workflow only reads it:
  `public.asn` ← `build-asn-data`, `public.asn_geo_pdb` ← `sync-peeringdb`, `public.asn_domain` ← `update-asn-domains`,
  `public.geo_ix_pdb` ← `sync-peeringdb`, `public.geo_eval` ← `build-geo-data`, `public.geofeed_urls` ← `sync-geofeeds`,
  `public.visitor_ips` ← external websites insert through `iplistener` (insert, or update of `last_seen_at` only); `resolve-ips` is its only deleter (exception to one writer: it never inserts or updates),
  `public.network_traces`, `public.traced_networks`, `public.ip_ptr_names`, `public.customer_name_networks` and `public.rdns_geo_layer` ← `resolve-ips`,
  `public.rdns_city_rules`, `public.rdns_hoiho_rules`, `public.rdns_hoiho_rejected_domains` and `public.rdns_llm_answers` ← `learn-rdns-rules`,
  `public.mlab_hop_names` ← `import-mlab`, `public.tor_relays` ← `sync-tor`, `public.vpn_addresses` ← `sync-vpn`, `public.attacker_ips` ← `sync-ipsum`, `public.forum_spam_ips` ← `sync-forum-spam`, `public.open_proxy_ips` ← `sync-proxies`, `public.c2_feed_servers` ← `sync-c2-feeds`, `public.botnet_c2_servers` ← `sync-threatfox`, `public.honeypot_hits` ← `sync-honeypots`, `public.location_fixes` ← `sync-location-fixes` (`build-geo-data` only reads it, for `75-location-fixes`).
- Schema changes go in `hatchet/schema` (idempotent `IF NOT EXISTS` statements), never by hand. A workflow runs DDL only
  for tables it writes: `ALTER TABLE` takes an ACCESS EXCLUSIVE lock even when the column exists.
- Secrets live only in the env file. Never put secrets or visitor IPs in Hatchet task inputs, outputs, log lines, or returned errors.
- A loop that can run for more than a few minutes logs its progress: one line with what there is to do, then at most one line a minute (`outputs.Pace`, `outputs.ProgressEvery`), counts only. `resolve-names` of `import-mlab` and `resolve-names`, `sample-names` and `trace` (how long scamper has run and how many traces it has written, `watchScamper`) of `resolve-ips` do; the lookups of `sync-geofeeds`, `update-asn-domains` and `propose-codes` log every N items, the lookups of `sync-arin-whois` log through `outputs.Pace`, and so does `search-github` of `sync-geofeeds`.
- Pass every error from `pgx.Connect` / `ParseConfig` through `schema.HideDSN`: pgx parse errors can echo the whole `PGSQL` value.
- The `R2` setting holds the secret key: errors about it use the fixed `publish.ErrInvalidR2`, never the value.
