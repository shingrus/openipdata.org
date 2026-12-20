# openipdata-site

The openipdata.org website: one static Go binary, `openipdata-site` (`net/http`, `html/template`, everything embedded). This file has the settings and the commands to run, test, release and install it. What each page does and why: [`docs/decisions/site.md`](../docs/decisions/site.md); the server design: [`docs/decisions/site-server.md`](../docs/decisions/site-server.md). Rules for agents: [`AGENTS.md`](../AGENTS.md), "Website".

## Settings

| Variable   | Default                                            | Meaning                                         |
|------------|----------------------------------------------------|-------------------------------------------------|
| `LISTEN`   | `127.0.0.1:8080`                                   | address to listen on                            |
| `GEO_MMDB` | `/var/lib/openipdata-site/data/openipdata-org-ip2geo.mmdb` | the ip2geo MMDB (GeoLite2-City layout; the old flat file is read too): city and country of an address, and in its metadata the scores |
| `RISK_MMDB` | `/var/lib/openipdata-site/data/ip2risk.mmdb` | the ip2risk MMDB (`OpenIPData-Risk`: hosting, Tor, VPN, Private Relay and botnet flags, score, level, reasons); a missing file means no Risk panel, and `risk_level` is `"unknown"` with no other risk key in the JSON |
| `ASN_MMDB` | `/var/lib/openipdata-site/data/openipdata-org-ip2asn.mmdb` | the ip2asn MMDB (GeoLite2-ASN layout; the old flat file is read too): network, AS number and announced prefix |
| `ASN_SQLITE` | `/var/lib/openipdata-site/data/asn-openipdata.sqlite3` | the SQLite file of the ASN pages (published by the worker as `asn-openipdata.sqlite3`); missing or unreadable = the ASN pages answer 503 |
| `REAL_IP_HEADER` | `X-Real-IP` | header that holds the visitor address (the server unit sets it too); set it to empty to use the address of the TCP connection |
| `TEST_IP` | (empty) | local work only: the visitor address of a request that comes straight from loopback without the `REAL_IP_HEADER` header; never set on a server |
| `V4_URL` | `https://v4.openipdata.org/` | URL on a name with an A record only; answers with the visitor's IPv4 address (see "Both addresses" in `docs/decisions/site.md`); empty = none |
| `V6_URL` | `https://v6.openipdata.org/` | URL on a name with an AAAA record only; answers with the visitor's IPv6 address; empty = none |
| `MCP_URL` | `https://mcp.openipdata.org/mcp` | where the MCP endpoint is (own host; `/mcp` on the main host is its description page and redirects a POST here); absolute `https://` URL with a path, never empty |
| `BEACON_ZONE` | empty | zone of the one-time names of the DNS row (`<token>.<zone>`, on the server `r.openipdata.org`), a lower-case host name; empty = no DNS row, no script, `/resolver` answers 404 |
| `REDIS_ADDR` | `127.0.0.1:6379` | loopback address of the Redis where our DNS server records the resolver of each name, where shared reports are kept, and where the lifetime counts of the MCP tool calls are kept (hash `stats:mcp`, no expiry; the DNS beacon counts of `openipdata-beacon` are in `stats:beacon`) |
| `SHARE` | `on` | `on` or `off`: `POST /share` (the Share button) saves a report for 30 days and `/report/<id>` serves it; `off` = no button, `POST /share` and `/report/...` answer 404; a page view never writes (see "Share" in `docs/decisions/site.md`) |
| `MAINTENANCE_TOKEN` | empty | the one secret of every endpoint the worker calls on the site (`GET /api/honeypot`, `GET /api/fixes`, `POST /api/fixes/ack`; sent as `Authorization: Bearer <token>`): 16 to 200 printable characters, no blank; empty or invalid (one log line, never the value) = the features behind it are off; `HONEYPOT_TOKEN` (its old name) is read only when `MAINTENANCE_TOKEN` is empty, with one log line; when both are set (valid or not) `HONEYPOT_TOKEN` is ignored, with one line asking to remove it, and an invalid `MAINTENANCE_TOKEN` is never replaced by it; `FIXES_TOKEN` is no longer read (a leftover one logs one line) |
| `HONEYPOT` | `on` | `on` or `off` (empty = `on`): the honeypot trap and `/api/honeypot`; works only with a valid token, otherwise the trap paths and the endpoint answer 404; any other value (e.g. `Off`) logs one line naming the variable and leaves the honeypot OFF (it never stops the start) |
| `FIXES` | `off` | `on` or `off` (empty = `off`): the location reports ("Use my location", the "Wrong location?" links, `/fix`, `/fix/location`, `/api/fixes`, `/api/fixes/ack`); works only with a valid token and Redis, otherwise all of them answer 404; any other value logs one line naming the variable and leaves the location reports OFF (it never stops the start) |
| `CF_ANALYTICS_TOKEN` | empty | the token of Cloudflare Web Analytics (32 lower-case hex): a cookie-free beacon script on indexable pages only (never a lookup, search, report, error or status page), and its two origins in the CSP; empty = no beacon; any other value logs one warning and also gives no beacon (it never stops the start). Set on the server only, never in the code or the unit: a line `CF_ANALYTICS_TOKEN=<token>` in `/etc/openipdata-site/openipdata-site.env`, which the site unit reads (`EnvironmentFile=-`); it takes effect on the next deploy or a restart of the live instance |
| `SITE_ORIGIN` | `https://openipdata.org` | origin of the share links, the canonical links, `robots.txt` and the sitemaps (an `https://` origin without path; `http://` only for `127.0.0.1` and `localhost`) |

An invalid `LISTEN`, a directory as `GEO_MMDB`, `ASN_MMDB` or `ASN_SQLITE`, or a `REAL_IP_HEADER` that is not a header name, a `BEACON_ZONE` that is not a lower-case host name, a `REDIS_ADDR` that is not a loopback `host:port`, a `SHARE` that is not `on` or `off`, a `SITE_ORIGIN` that is not an origin, an `MCP_URL` that is not an absolute `https://` URL with a path, or a `V4_URL` / `V6_URL` that is neither empty nor an absolute `https://` URL (`http://` is accepted only for `127.0.0.1` and `localhost`, for local tests) stops the start with a message naming the variable.

## Run locally

    cd site
    GEO_MMDB=../openipdata-org-ip2geo.mmdb ASN_MMDB=../openipdata-org-ip2asn.mmdb ASN_SQLITE=../2026-11-14_asn.sqlite3 LISTEN=127.0.0.1:8090 go run .

To see the map, build your own tiny geo MMDB with a real prefix and `-geonames` (the commands in "Test" below with a real prefix such as `1.1.1.0/24` as Sydney, AU and a one-line GeoNames file for Sydney) and open `/?1.1.1.1`; a row with a country and no city (for example `8.8.8.0/24`, US) shows the highlighted country. Then open http://127.0.0.1:8090. `../2026-11-14_asn.sqlite3` is a sample of the worker's SQLite file in the repo root (git-ignored; read only, never copy it into `site/`); without `ASN_SQLITE` the ASN pages answer 503. Try `/as15169`, `/asn-google-llc`, `/top-asn-by-ip-address` and `/api/as15169`. A browser caches these pages for 5 minutes: add a query like `?r=2` to see a changed page. Use `/?<ip>` with a public address to see a result (the visitor is unknown locally; to try the visitor path send `curl -H 'X-Real-IP: 1.1.1.1' 127.0.0.1:8090/`). The fixtures in `testdata/` only know documentation addresses, which the page treats as not public, so the tests replace the public check; to see a full panel in a browser build your own tiny MMDBs with a real prefix. `/healthz` answers `ok <version>` (`ok dev` for a local build).

## Test

    cd site
    go vet ./... && go test -race ./...

`testdata/stamped.mmdb` and `testdata/unstamped.mmdb` are tiny fixtures with documentation addresses (192.0.2.0/24, 2001:db8::/32) and made-up numbers, built with the `geo` and `stamp` commands of `mmdbbuilder` (flat files) and then `mmdbbuilder convert -db <flat> -out <new>` (GeoLite2-City layout; the stamp in the metadata is kept).

`testdata/lookup-geo.mmdb` and `testdata/lookup-asn.mmdb` (the new GeoLite2 layouts) and `lookup-geo-flat.mmdb` and `lookup-asn-flat.mmdb` (the old flat layout, kept for the switch test `TestFlatAndNewLayoutsAgree`) are the lookup fixtures, documentation addresses only. `lookup-geo.mmdb`: 203.0.113.0/24 and 2001:db8::/32 are Lisbon, Portugal, with coordinates (38.7167, -9.1333, so they get the map with the aim); 198.51.100.0/24 is Spain with no city (and so no coordinates: the country map); 192.0.2.0/24 is absent (no map). For the prefix pages it also has 198.18.0.0/25 Lisbon, 198.18.0.128/26 Spain with no city (the rest of 198.18.0.0/24 is absent), and 198.18.1.0/25 Lisbon and 198.18.1.128/25 Porto (no coordinates); the source CSV is `203.0.113.0/24,PT,,Lisbon`, `2001:db8::/32,PT,,Lisbon`, `198.51.100.0/24,ES,,`, `198.18.0.0/25,PT,,Lisbon`, `198.18.0.128/26,ES,,`, `198.18.1.0/25,PT,,Lisbon`, `198.18.1.128/25,PT,,Porto`. `stamped.mmdb` and `unstamped.mmdb` have Lisbon with no coordinates (the file as published before coordinates existed: no map). `lookup-asn.mmdb`: AS64500, handle `EXAMPLE-NET`, organisation "Example Net", for 203.0.113.0/24 and 2001:db8::/32. They were made with the repo's `mmdbbuilder` (built from `mmdbbuilder/`, nothing in `site/` is involved):

    # geo: a gzipped CSV in the layer layout, named like a layer
    printf 'prefix,country,region,city,source\n203.0.113.0/24,PT,,Lisbon,fixture\n2001:db8::/32,PT,,Lisbon,fixture\n198.51.100.0/24,ES,,,fixture\n198.18.0.0/25,PT,,Lisbon,fixture\n198.18.0.128/26,ES,,,fixture\n198.18.1.0/25,PT,,Lisbon,fixture\n198.18.1.128/25,PT,,Porto,fixture\n' | gzip -c > 90-fixture.csv.gz
    # one GeoNames-format line (tab separated, 19 columns) for the city; the real cities1000.txt works the same
    printf '2267057\tLisbon\tLisbon\tLisboa,Lisbonne\t38.71667\t-9.13333\tP\tPPLC\tPT\t\t14\t\t\t\t517802\t\t\tEurope/Lisbon\t2024-01-01\n' > cities1000.txt
    mmdbbuilder geo -out site/testdata/lookup-geo-flat.mmdb -geonames cities1000.txt 90-fixture.csv.gz
    mmdbbuilder convert -db site/testdata/lookup-geo-flat.mmdb -out site/testdata/lookup-geo.mmdb -geonames cities1000.txt

    # asn: one ipverse-style directory as/64500/aggregated.json
    echo '{"asn":64500,"metadata":{"handle":"EXAMPLE-NET","description":"Example Net","countryCode":"PT"},"prefixes":{"ipv4":["203.0.113.0/24"],"ipv6":["2001:db8::/32"]}}' > as/64500/aggregated.json
    mmdbbuilder asn -in as -out site/testdata/lookup-asn-flat.mmdb
    mmdbbuilder convert -db site/testdata/lookup-asn-flat.mmdb -out site/testdata/lookup-asn.mmdb

`testdata/lookup-geo-anycast.mmdb` is `lookup-geo.mmdb` plus 198.18.9.0/24 (PT, Lisbon) with `traits.is_anycast` true (the anycast tests; every other record has no `traits`). The builder drops nothing here, but the anycast mark needs a ping file, so a test hook makes it through the real `-anycast` path (`TestWriteSiteAnycastFixture` skips unless `ANYCAST_FIXTURE` is set):

    cd mmdbbuilder && ANYCAST_FIXTURE=../site/testdata/lookup-geo-anycast.mmdb go test -run TestWriteSiteAnycastFixture .

`testdata/lookup-risk.mmdb` is the risk fixture (documentation addresses: 203.0.113.0/24 hosting, .9 a Tor exit, .10 a botnet server `Cobalt Strike`, .12 a Tor relay, .16 to .23 Private Relay; 203.0.113.128/25 has only a `residential` connection, .32 is a Tor relay in the hosting /24 whose `mobile` row the builder drops (hosting wins); 203.0.113.64/26 is a non-hosting `mobile` /24 part with a Tor relay at .70; 198.51.100.128/28 is a non-hosting network with the known bot `googlebot` (crawler) and 198.51.100.144/28 with `chatgpt-user` (user), neither with a score (score 0); 198.51.100.64/27 is a non-hosting network with the cloud `aws/eu-west-1` and 198.51.100.96/27 has only the cloud `cloudflare` (no flag, score 0); 198.51.100.160/27 is a non-hosting network with a VPN: .161 `mullvad`, 198.51.100.176/28 a range with no provider (score 40, medium); 198.51.100.240/28 is a non-hosting network with `attacker` at .241 (5 lists, score 70, high since 2026-12-04); 198.51.100.0/27 is a non-hosting network with `spam` at .20 (3 reports, last 2026-12-01, score 40); 198.51.100.208/28 is a hosting network with `spam` at .209 (12 reports, last 2026-12-02, score 65); 198.18.7.0/24 is a non-hosting network with `attacker` (5 lists) at .1 to .5, so every address of it carries `network_flagged` 5 (an unflagged one such as 198.18.7.9 has only that key, score 0); 198.18.10.0/24 is a non-hosting network with an open `proxy` at .1 (score 75, high); every other public address, IPv4 and IPv6, carries only `unannounced` (score 20, low), because the file has network rows, so the builder seeds the flag over public space no row covers; its input starts with the line `#network-types isp=64501`, so the metadata has `network_types` = `isp=64501` and the network page of AS64501, which has the category business in the ASN test fixture, shows the Type ISP). The builder drops documentation addresses, so a test hook builds it (`TestWriteSiteRiskFixture` skips unless `RISK_FIXTURE` is set):

    cd mmdbbuilder && RISK_FIXTURE=../site/testdata/lookup-risk.mmdb go test -run TestWriteSiteRiskFixture .
    cd mmdbbuilder && RISK_FIXTURE_SKIPPED=../site/testdata/lookup-risk-skipped.mmdb go test -run TestWriteSiteRiskSkippedFixture .

Keep `lookup-risk-skipped.mmdb` as it is: it has no `flags` key, so it stands for an old-style file in `TestUnknownFlags` (regenerating it would give it one).
`.gitignore` lets these seven `.mmdb` files into Git.

The map tests (`world_test.go`, `worldmap_test.go`) write a tiny `world.bin` with test code that follows the format comment of `world.go` (round trip, every kind of damage rejected), and cover the embedded file (small states are there), clipping (inside, outside, crossing, a ring that covers the frame), the antimeridian, the projection scale at high latitudes, the path encoding, the three page states, a city without coordinates, invalid coordinates, no map on the ASN pages, the place block layout, and the size limits for the 16 places of the size budget. `go test -bench 'DrawMap|ParseWorld' -run xxx` measures drawing and decoding. `tools/mapdata` has its own tests.

The ASN tests (`asn_test.go`) build a tiny SQLite file in a temp dir with the same `CREATE TABLE` statements as the worker (documentation prefixes and made-up names only), so no SQLite file is in Git. They cover every route and redirect, unknown and out-of-range numbers, the caps (500 prefixes, 100 and 500 networks), missing fields and bad JSON, the JSON endpoint, the lookup redirect and the link in the panel, the 503 state, reload on file change under `-race`, the cache headers with `ETag` and 304, and page size limits. The prefix tests (`prefix_test.go`) cover the index (both families, the same prefix from two networks, skipped entries, the ends of the address space), every redirect and error of `/prefix/`, noindex, the head, one and several places, the 20,000-record limit (made small in the test), the links on the network page and in the lookup panel, and the CIDR in the lookup box.

## Release

The `Publish site binary` workflow (`.github/workflows/site.yml`) runs the checks, builds a static linux/amd64 binary and replaces the assets of the rolling GitHub release `site`: `openipdata-site-linux-amd64` and its `.sha256`. The build is `CGO_ENABLED=0`, so the binary is static; the SQLite driver (`modernc.org/sqlite`) is pure Go. The release is never marked latest.

To release, tag a commit that is on `master` and push the tag:

    git tag site-YYYY-MM-DD && git push origin site-YYYY-MM-DD

Push the master commit first, then the tag. A tag whose commit is not on master yet only tests and builds; after merging, delete and push the tag again: `git push origin :refs/tags/<tag>` then `git push origin <tag>`. Tag names use only letters, digits, `.`, `_` and `-`.

A second release on the same day gets a suffix, like `site-2026-11-15b`. The Run workflow button (Actions tab) still works on `master`; GitHub shows it only once the workflow file is on `master`.

Guard: a run publishes only on `master`, or for a `site-*` tag whose commit is already on `master`. Any other ref (a branch, a tag on an unmerged commit) only tests and builds.

`/healthz` answers `ok <version>`: `ok site-2026-11-15@<sha>` for a tag release, `ok <sha>` for a Run workflow release. The release notes name the tag and the commit.

Rollback: tag an older `master` commit (for example `site-2026-11-16-rollback` on the commit you want) and push the tag; it passes the guard and publishes that older build. The updater then installs it.

## Server

One Ubuntu 24.04 VM runs nginx and the site behind Cloudflare. Only Cloudflare reaches nginx. Everything is installed by one script from a git clone:

    cd openipdata.org/infra/site
    sudo ./init-openipdata-site.sh

The script is idempotent: rerun it after `git pull` to update scripts, units and the nginx file. It never overwrites `/etc/openipdata-site/openipdata-site.env`.

The TLS certificate is the one step the script does not do. Without it, everything else is installed, the nginx site stays disabled and the script prints what to do: put a Cloudflare API token (Zone:DNS:Edit for the zone) into `/root/.secrets/cloudflare.ini` (mode 0600, content `dns_cloudflare_api_token = <token>`), run

    sudo certbot certonly --dns-cloudflare --dns-cloudflare-credentials /root/.secrets/cloudflare.ini -d openipdata.org -d '*.openipdata.org'

The certificate covers `openipdata.org` and `*.openipdata.org`. www.openipdata.org is not served: it gets the default-deny answer (444, or a rejected TLS handshake on 443).

and rerun the script. Renewals run by the certbot timer; the deploy hook `/etc/letsencrypt/renewal-hooks/deploy/reload-nginx.sh` runs `nginx -t && systemctl reload nginx`.

DNS beacon (resolver check on `r.openipdata.org`): rerun the script. It takes the VM's public addresses from `v4.openipdata.org` and `v6.openipdata.org` when they are addresses of this machine; `PUBLIC_IPV4` and `PUBLIC_IPV6` in `/etc/openipdata-site/openipdata-site.env` override that (needed only behind NAT). With no IPv4 address found the whole beacon setup is skipped. The script installs Knot DNS, Redis and the unit `openipdata-beacon` (binary from the release `site`, asset `openipdata-beacon-linux-amd64`, installed by `openipdata-site-update`), writes the zone from `infra/site/knot/` and prints the two DNS records to add (`r NS ns-r.openipdata.org`, `ns-r A <ip>`, DNS only) and the one-time certbot command for `*.r.openipdata.org` (the DNS challenge is answered by Knot). Checks on the VM: `sudo knotc conf-check`, `dig @<ip> <32hex>.r.openipdata.org` then `redis-cli hgetall beacon:<32hex>`, and, once the certificate exists, `curl https://<32hex>.r.openipdata.org/`. The site learns the zone from the drop-in `/etc/systemd/system/openipdata-site@.service.d/beacon.conf`, which the script writes only while the nginx site for the one-time names is enabled. Details: `beacon/README.md`.

The release `site` must exist first (Actions tab, `Publish site binary`, Run workflow, on `master`); until then the updater says "no release yet" and the timer installs the binary as soon as it appears.

| Unit (timer)                                  | Runs as            | What it does                                                                                       |
|-----------------------------------------------|--------------------|----------------------------------------------------------------------------------------------------|
| `openipdata-site@8080`, `openipdata-site@8081` | `openipdata-site` | the site on `127.0.0.1:<port>` (template, the instance name is the port), from `/opt/openipdata-site/slot-<port>/openipdata-site`, no secrets; one is live, the other idle |
| `openipdata-site-update` (every 2 min)        | root               | installs a new binary on the idle port, checks it, switches nginx to it; a bad build never touches the live side |
| `openipdata-mmdb-pull` (every 10 min)         | `openipdata-site`  | downloads `openipdata-org-ip2geo.mmdb`, `openipdata-org-ip2asn.mmdb` and `asn-openipdata.sqlite3` from the release `latest` |
| `openipdata-cf-ips` (weekly, and at install)  | root               | refreshes the Cloudflare ranges in `/etc/nginx/conf.d/cloudflare-realip.conf`, `nginx -t`, reload  |

Paths: scripts in `/opt/openipdata-site/bin`, binaries in `/opt/openipdata-site/releases/<sha256>` with the links `slot-8080` and `slot-8081` pointing at two of them, upstream files in `/etc/nginx/openipdata-site/` (`upstream-8080.conf`, `upstream-8081.conf`) and the link `/etc/nginx/conf.d/openipdata-site-live.conf` to the live one, the MMDBs and the SQLite file in `/var/lib/openipdata-site/data` (public data, with `<name>.key` change keys), updater state in `/var/lib/openipdata-site/state` (root only: `installed.sha256`, `bad.sha256`), settings in `/etc/openipdata-site/openipdata-site.env`, nginx in `/etc/nginx/sites-available/openipdata.org.conf`, `v46.openipdata.org.conf` and `default-deny.conf`.

How it behaves:

- Updater (blue/green): it fetches the `.sha256` asset. A missing or empty one means no release yet or an upload in progress: try later, no ping. The same hash as the installed one: nothing to do. A hash in `bad.sha256` is never tried again (the alert is repeated each run) until a different build is released. Every run first starts the live instance if it is not active. A deploy:
  1. The idle port is the other one than the live port; the live port is always read from the link `openipdata-site-live.conf` (nothing else records it). The binary is downloaded into `releases/<sha>.tmp`, and `-version` is run unprivileged with a 10 second limit.
  2. `slot-<idle>` is pointed at the new release, `openipdata-site@<idle>` is restarted, and `/healthz` on the idle port must answer exactly `ok <version>` within 20 seconds. If not, the idle instance is stopped, the slot is put back, the hash goes to `bad.sha256` and `/fail` is pinged. The live side is never touched.
  3. The link is switched to `upstream-<idle>.conf`, `nginx -t` runs and nginx is reloaded gracefully (old workers finish their requests on the old port). If `nginx -t` or the reload fails, the link is put back, the idle instance is stopped and `/fail` is pinged, but the build is not marked bad. If nginx is not running (site not enabled before the certificate), the link is just kept.
  4. Only the live instance is enabled (the new one is enabled, the old one disabled). After 10 seconds of draining the old instance is stopped (graceful shutdown finishes in-flight requests; an old nginx worker that still has a connection then uses the new instance, the `backup` in its upstream file), the hash is recorded and `live: <port> (version ...)` is logged.
  5. The next deploy uses the other port. It keeps the directories both slots point to plus the 3 newest.
- Data puller (`openipdata-mmdb-pull`; the two MMDBs and `asn-openipdata.sqlite3`): one unauthenticated, conditional GitHub API call per run: the response ETag and body are saved (`.release.etag`, `.release.json`, written only after a fully successful run) and sent back as `If-None-Match`; on 304 the saved JSON is used, and every file is still checked against its key, so a deleted MMDB is downloaded again. A file is downloaded when its asset `digest` (or `updated_at|size` when there is no digest) differs from the saved key; the size and digest are checked, then it is renamed over the old file. The site notices a new file within 30 seconds. A failure, or an MMDB asset that is not in the release, keeps the old file and pings `/fail`; the other files are still pulled. The SQLite file is the one asset that may be absent: with no local copy yet the puller logs `asn-openipdata.sqlite3 is not published yet` and the run counts as successful; once a local copy exists, an absent asset is a failure like the others.

  Risk file: after the release part the puller also fetches `ip2risk.mmdb` from the worker's private R2 bucket (key `internal/risk/ip2risk.mmdb`; never on the release). The R2 URL (`https://<key-id>:<secret>@<account-id>.r2.cloudflarestorage.com/<bucket>`, a Cloudflare token with Object Read only) is the secret `R2_SITE` in `/etc/openipdata-site/openipdata-site.env`. The request is conditional (`If-None-Match`, ETag in `ip2risk.mmdb.etag`) and SigV4-signed; the script unsets `R2_SITE` from its environment at once and gives curl the secret on stdin, so it is never in a command line, a log or another file. The body must match the object's `x-amz-meta-sha256` and contain the MMDB marker, else the old file stays and `/fail` is pinged. Empty `R2_SITE` = the step is silently off; a missing object with no local copy logs `risk file: not uploaded yet` (not a failure).
- Cloudflare: `cf-ips` refuses an empty list or an invalid CIDR, writes through `.tmp` plus rename, and restores the old file when `nginx -t` fails. nginx answers 444 to any peer that is not a Cloudflare range, and takes the visitor address from `CF-Connecting-IP`, so `$remote_addr` and the access log (`/var/log/nginx/openipdata.org.access.log`) hold the visitor. `/healthz` is a 404 through nginx; the updater asks the instance port directly.
- Firewall: ufw allows the ports sshd really listens on (`sshd -T`; with none found it falls back to the OpenSSH profile or 22/tcp and warns), 80/tcp and 443/tcp, denies the rest of incoming.
- nginx default-deny: `default-deny.conf` (catch-all servers: 444 on port 80, rejected TLS handshake on 443) needs no certificate and is always enabled, so the origin is closed even before the certificate exists.
- Pings: set `HC_PING_SITE` and `HC_PING_MMDB` (healthchecks.io URLs) in the env file. A normal run pings the URL, a failure pings `<url>/fail`, an empty value does nothing. The URLs are never logged.
- Notification: set `NTFY_URL` (`https://ntfy.sh/<long random topic>`, subscribe to the topic in the ntfy app) and the updater sends one push `site deployed: <version>` when a new build goes live. Nothing else sends; empty does nothing; a failed push only logs. The topic name is the secret and is never logged. The init script never overwrites the env file, so on an existing VM add the `NTFY_URL=` line by hand.

Settings (`/etc/openipdata-site/openipdata-site.env`): `GITHUB_REPO` (default `shingrus/openipdata.org`), `HC_PING_SITE`, `HC_PING_MMDB`, `NTFY_URL`. The site itself is configured in its unit (`LISTEN=127.0.0.1:<port>`, `GEO_MMDB`, `ASN_MMDB`, `ASN_SQLITE`, `REAL_IP_HEADER=X-Real-IP`, `V4_URL`, `V6_URL`).

Which side is live: `readlink /etc/nginx/conf.d/openipdata-site-live.conf` (the port is in the name).

Logs: `journalctl -u 'openipdata-site@*' -f`, `-u openipdata-site-update`, `-u openipdata-mmdb-pull`, `-u openipdata-cf-ips`; nginx in `/var/log/nginx/`. Timers: `systemctl list-timers 'openipdata-*'`.

Roll back by hand (the idle instance still points at the previous release). Stop the update timer first if the newer build must not come back:

    systemctl stop openipdata-site-update.timer
    readlink /etc/nginx/conf.d/openipdata-site-live.conf        # live port, say 8081; the other one is idle (8080)
    readlink /opt/openipdata-site/slot-8080                      # the previous release
    systemctl start openipdata-site@8080
    curl -fsS http://127.0.0.1:8080/healthz                      # must answer ok <version>
    ln -sfn /etc/nginx/openipdata-site/upstream-8080.conf /etc/nginx/conf.d/openipdata-site-live.conf.tmp
    mv -Tf /etc/nginx/conf.d/openipdata-site-live.conf.tmp /etc/nginx/conf.d/openipdata-site-live.conf
    nginx -t && systemctl reload nginx
    systemctl enable openipdata-site@8080 && systemctl disable openipdata-site@8081
    systemctl stop openipdata-site@8081
    echo <older-sha> > /var/lib/openipdata-site/state/installed.sha256

The updater installs whatever the release `site` has when it differs from `installed.sha256`, so a manual rollback holds only while the timer is stopped; start it again after a fixed build is released.

To stop the site on purpose: `systemctl disable --now openipdata-site@<live port>` (the updater only restarts an enabled live instance), or stop `openipdata-site-update.timer`.
