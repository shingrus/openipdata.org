# Location fixes

Visitors' own location reports, collected for a later correction layer (2026-12-15, owner). This change only COLLECTS: no layer file and no change to `build-geo-data`. A layer (for example `75-browser`) comes only after the rows are measured against RIPE Atlas (AGENTS.md, "Measure before building").

Flow, the same as the honeypot: the site holds new rows in memory, writes them to Redis every minute (a capped Redis stream, a ring buffer), and the worker's `sync-location-fixes` pulls them through a token-protected endpoint into `public.location_fixes`, then tells the site to delete what it has stored. No full visitor address is ever stored, logged or sent to the worker.

## Sources

- `browser`: the Geolocation API on the visitor's own page `/` and on the `/fix` form page (never `/?<ip>`, a report, the thanks or any other page; the address comes from the connection, so it cannot be faked), and only when the visitor's own address is public (`fxPublic`) and fixes are on. Script `geo.js` (new; inline with its CSP hash like the other scripts, last in the body, only on those two pages). On /fix too, the silent send when the permission is already granted happens, and the report is always for the visitor's own network, whatever the form's `ip` field says (owner, 2026-12-16). On load it asks `navigator.permissions.query({name:"geolocation"})`:
  - `granted` (the visitor allowed it on an earlier visit): reads the position silently and sends it. No prompt.
  - `prompt` or no Permissions API: shows the button "Use my location" in the place block (the hidden button is in the HTML; the script only un-hides it). Only a click calls `getCurrentPosition`, so the browser's own prompt appears only after a click (owner, 2026-12-15: no prompt on page load; reasons: browsers block or hide prompts without a click, a refusal is remembered for the whole site, Lighthouse marks it down, and the visitor must know why before being asked).
  - `denied`: nothing is shown.
  - The note "Kept: your network and position to ~1 km" (hidden in the HTML) appears with the button and after a silent send, so the visitor always sees what is kept (owner, 2026-12-15).
  - `getCurrentPosition` options: `enableHighAccuracy: false`, `timeout: 10000`, `maximumAge: 600000`. After a send the button (if shown) says "Thanks" and is disabled; an error leaves it as it was. Nothing is stored on the device.
  - Send: `POST /fix/location`, `Content-Type: application/x-www-form-urlencoded`, body `lat=<deg>&lon=<deg>&acc=<metres>`, header `X-Fix: 1` (a cross-site page cannot send it without a CORS preflight, which the site never allows), `fetch` with a 10 s abort. Answer `204` (also for a dropped repeat or a reading worse than 100 km), `400` for a bad body, `403` without `X-Fix` (like `/share`), `404` when fixes are off.
- `form`: the page `/fix` (GET shows it, POST sends it). Fields: `ip` (an address or a prefix; prefilled from `?ip=` when that is a valid address or prefix, else with the visitor's own address), `country` (a select of the site's country list, required), `city` (text, at most 80 runes, may be empty), `note` (text, at most 200 runes, may be empty). A good POST answers `303` to `/fix?sent=1`, which shows the page with a short "Thanks". A bad field shows the form again (status 400) with one short message and the values kept. Any address or prefix may be reported (owner, 2026-12-15); `own` records whether the reporter's address is inside it, so reports about other people's networks can be weighted down later. The /fix page carries the same "Use my location" button and script as the visitor's own page (2026-12-16, owner): in the panel head (`.head.hs`, `.sh`), only on the form (not the thanks) and only when the visitor's own address is known and `fxPublic` (so no 6to4, private or unknown address); it sends a `browser` report for the visitor's own network through `POST /fix/location`, whatever the `ip` field says; its note `#geo-n` sits in the `.note` line ("Kept: the network, not the address." plus, once shown, "Your location: your own network, to ~1 km."); the policy is `s.cspGeo`: the head and theme hashes, the `geo.js` hash and `connect-src 'self'`, no `panel.js` hash.
  - The page is `noindex`, not in the sitemap, `Cache-Control: no-store`, no canonical or description. It has a short `.note` saying what is kept: "Kept: the network, not the address." (plus, when the button is shown, the hidden `#geo-n` span).
  - Links to it: "Wrong location?" next to the place on the visitor's own page and on a lookup page `/?<ip>` (`/fix?ip=<ip>`).

## A row

Never the full address of anybody. Fields (JSON names of the collector API; columns of the table in brackets where different):

- `id` (`stream_id`): the Redis stream id, `<ms>-<seq>`.
- `source`: `browser` or `form`.
- `prefix`: canonical masked prefix. Browser: the reporter's address masked to /24 (IPv4) or /48 (IPv6). Form: an address is masked to /24 or /48; a prefix keeps its length but is masked and limited to /8 to /24 (IPv4) or /19 to /48 (IPv6) (a longer one is cut to /24 or /48). Only public addresses (the site's own public check).
- `own`: browser always true; form: the reporter's address is inside `prefix`.
- `lat`, `lon`: browser only, rounded to 2 decimals (about 1 km); latitude -90..90, longitude -180..180; exactly 0,0 is dropped.
- `acc` (`accuracy_m`): browser only, the accuracy in whole metres (rounded up), 1..100000; a reading worse than 100 km is dropped.
- `country`, `city`, `note`: form only. `country` is an ISO code from the site's country list; `city` and `note` are trimmed, control characters, format characters and U+FFFD removed (the worker refuses U+FFFD), cut to the lengths above, and anything that is or looks like an IP address in them is replaced by `[ip]` (so nobody can store a full address through the note); empty = absent. The country list of the form is the countries of the loaded ASN data, by name (no ASN data: `/fix` answers 503).
- `geo_country`, `geo_city`: the site's own answer at that time (ISO code; English city name), for the reporter's address (browser) or the first address of `prefix` (form); absent when unknown.
- `asn`: the network of that same address, absent when unknown.
- `risk`: the true flags of the risk file for that address (sorted; names as the risk file has them, for example `tor`, `vpn`, `relay`, `hosting`, `cloud`); absent when none or when the risk file is not loaded.
- `at` (`reported_at`): server time when the site got it, RFC 3339 UTC, whole seconds.

## Limits on the site

- The reporter's address (IPv4, or the IPv6 /48) is held only in memory for these limits and never written anywhere.
- `POST /fix` and `POST /fix/location` need `Sec-Fetch-Site: same-origin` when the browser sends it, otherwise an `Origin` equal to the site's origin or the request's own host; else 403.
- 6to4 (`2002::/16`) is refused (its /48 holds a whole IPv4 address): browser 204 dropped, form 400.
- At most 1,000 rows a minute are taken in all; more are dropped and counted (browser 204, form 429). Only a row that is taken counts: a repeat or a reporter over its own limits never uses up the minute.
- A 6to4 visitor gets neither the button nor the link.
- Browser: one row per reporter, `prefix` and rounded position per UTC day (a repeat answers 204 and is dropped); at most 10 browser rows per reporter per UTC day.
- Form: at most 5 rows per reporter per hour and 20 per UTC day; over that the page answers 429 with one short message.
- The limiter holds at most 50,000 reporters and is cleared at the UTC day change; when full, one other entry is forgotten (counted), so many addresses can never shut new visitors out.
- nginx: `/fix` and `/fix/location` have their own zone `openipdata_fix`, 1 request per second per address, burst 5, body at most 4 KB.

## Memory, Redis and the collector API

- Rows wait in memory, at most 5,000 between two flushes (more are dropped and counted). Every minute: pipelines of 500 `XADD fx:rows MAXLEN ~ 100000 * r <row JSON>` (a failed chunk keeps only the unsent rows; a failure in the middle of a chunk can store a row twice under two ids), then `XTRIM fx:rows MINID <now - 7 days, in ms>` (owner: kept at most 7 days in Redis; that limit matters only when the worker is down). Redis down: the rows stay in memory until the cap. A final flush on shutdown. Counts of dropped rows go into one log line per flush at most, never an address.
- Off unless `FIXES=on` (default off) and `MAINTENANCE_TOKEN` is valid (16 to 200 printable characters, no blank) and Redis is set. 2026-12-16, owner: one MAINTENANCE_TOKEN for every worker-to-site endpoint; HONEYPOT_TOKEN is still read as its old name; each feature has its own on/off (`HONEYPOT`, `FIXES`). A `FIXES` value other than `on` or `off` logs one line and leaves the reports off (it never stops the start); `FIXES_TOKEN` is no longer read (a leftover one logs one line). Off means: no button, no links, `/fix` and `/fix/location` answer as an unknown path (a POST gets the same 405 as any unknown path). The visitor's own page links plain `/fix` (never its address in the URL); a lookup page links `/fix?ip=<ip>`.
- `GET /api/fixes[?after=<id>]` with `Authorization: Bearer <MAINTENANCE_TOKEN>` (compared in constant time; anything else answers as an unknown path): `{"rows":[...],"more":<bool>}`, oldest first, at most 5,000 rows after `after` (`XRANGE fx:rows (<after> + COUNT 5001`, or from `-` without `after`; the 5,001st only sets `more`), `no-store`, an invalid `after` answers 400. A stream entry that is not a valid row is sent with its id only, so the worker counts it as bad and acks past it.
- `POST /api/fixes/ack` with the same header, body `upto=<id>`: deletes every row up to and including `upto` (`XTRIM fx:rows MINID <upto + 1 in seq>`); answers `{"deleted":<n>}`.

## Worker: `sync-location-fixes`

- Every hour at :27 UTC, its own concurrency limit of 1, `taskRetry`. Setting `LOCATION_FIXES_FEED` in the worker env file: `<URL>|<token>` (a secret; the URL is the site's `/api/fixes`; https only; empty = the workflow does nothing and says `skipped`). Never logs or returns the URL, the token, a prefix or a row.
- Each run: `schema.EnsureLocationFixes`, then pages: GET (with `after` = the last id of the previous page of this run), parse strictly, insert the good rows (`ON CONFLICT (stream_id) DO NOTHING`) in one transaction per page, commit, then ack the last id of the page (bad rows are acked too, so they cannot block the stream). Stops when `more` is false, after 100 pages, or on the first fetch or ack failure (the rows already stored stay; the next run reads the rest again and the duplicates are ignored). A redirect is never followed (it could carry the token).
- The row JSON is a pair kept equal by hand: `fixRow` (`site/fixes.go`) and `rawRow` (`hatchet/locationfixes/parse.go`). The worker checks the texts again: an IPv4 dotted quad or an IPv6 address anywhere in `city`, `note` or `geo_city`, or a Unicode format character, makes the row bad ("address in text").
- Strict parsing: body at most 32 MB, at most 5,000 rows a page; every field checked against the rules of "A row" (id format, source, canonical masked prefix and lengths, ranges, country code of two capital letters, text lengths, at most 16 risk flags of lowercase letters and `_`, `at` at most one day in the future); a bad row is counted by reason, never echoed.
- Table `public.location_fixes` (writer: `sync-location-fixes` only):
  `stream_id text PRIMARY KEY, source text NOT NULL, prefix cidr NOT NULL, own boolean NOT NULL, lat numeric(5,2), lon numeric(6,2), accuracy_m integer, country text, city text, note text, geo_country text, geo_city text, asn bigint, risk_flags text[], reported_at timestamptz NOT NULL, stored_at timestamptz NOT NULL DEFAULT now()`.
  Rows are kept (no prune yet).
- Output: counts only (`pages`, `rows`, `stored`, `duplicates`, `bad` by reason, `acked`, `status`).
