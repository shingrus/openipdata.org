// Package schema creates and upgrades the Postgres tables the workflows share:
// public.asn, public.asn_domain, public.asn_geo_pdb, public.geo_ix_pdb, public.geo_eval,
// public.geofeed_urls, public.visitor_ips, public.network_traces, public.traced_networks,
// public.ip_ptr_names, public.rdns_geo_layer, public.tor_relays and public.botnet_c2_servers. Each table has one writer (see AGENTS.md); a workflow runs DDL only for
// tables it writes (Ensure, EnsureGeoEval for the read-only build-geo-data, EnsureGeofeedURLs
// for sync-geofeeds, EnsureVisitorIPs and EnsureRDNS for resolve-ips, EnsureMLab for import-mlab, EnsureTor for sync-tor, or EnsureBotnetC2 for sync-threatfox, or EnsureHoneypotHits for sync-honeypots, or EnsureLocationFixes for sync-location-fixes, or EnsureVPN for sync-vpn, or EnsureAttackers for sync-ipsum, or EnsureForumSpam for sync-forum-spam, or EnsureOpenProxies for sync-proxies, or EnsureC2Feeds for sync-c2-feeds).
package schema

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is satisfied by *pgx.Conn, *pgxpool.Pool, and pgx.Tx.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// geoEvalStatement creates public.geo_eval. build-geo-data runs it alone
// (EnsureGeoEval), so it must stay a single self-contained statement.
// One row per build-geo-data run: the scores of the MMDB it built. published
// is set once that MMDB has been published; the latest such row is the
// baseline the next publish is compared with.
const geoEvalStatement = `CREATE TABLE IF NOT EXISTS public.geo_eval (
		id BIGSERIAL PRIMARY KEY,
		run_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		date_tag TEXT,
		metrics JSONB NOT NULL,
		published BOOLEAN NOT NULL DEFAULT false
	)`

// geofeedURLsStatements create public.geofeed_urls: every geofeed URL ever found, with
// when it was seen and checked. sync-geofeeds is its only writer and runs only these
// statements (EnsureGeofeedURLs), never Ensure. The table already exists in production
// (made by an older tool), so the definition must stay exactly as it is there.
var geofeedURLsStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.geofeed_urls (
		id BIGINT GENERATED ALWAYS AS IDENTITY NOT NULL,
		url TEXT NOT NULL,
		first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		last_checked_at TIMESTAMPTZ NULL,
		last_success_at TIMESTAMPTZ NULL,
		last_fetch_status TEXT NULL,
		sources TEXT[] NOT NULL DEFAULT '{}'::text[],
		result_text TEXT NULL,
		CONSTRAINT geofeed_urls_pkey PRIMARY KEY (id),
		CONSTRAINT geofeed_urls_url_key UNIQUE (url)
	)`,
	`CREATE INDEX IF NOT EXISTS geofeed_urls_last_seen_at_idx ON public.geofeed_urls USING btree (last_seen_at)`,
	`CREATE INDEX IF NOT EXISTS geofeed_urls_last_checked_at_idx ON public.geofeed_urls USING btree (last_checked_at)`,
}

// visitorIPsStatement creates public.visitor_ips: the IPs of active visitors, inserted
// by external websites (resolve-ips reads it and deletes the rows it no longer needs; it
// never inserts or updates). resolve-ips runs this one statement
// (EnsureVisitorIPs) so it never locks the table the websites write to: no ALTER, no extra index.
const visitorIPsStatement = `CREATE TABLE IF NOT EXISTS public.visitor_ips (
		ip inet PRIMARY KEY,
		source text NOT NULL,
		first_seen_at timestamptz NOT NULL DEFAULT now(),
		last_seen_at timestamptz NOT NULL DEFAULT now()
	)`

// rdnsStatements create the tables resolve-ips writes (EnsureRDNS).
var rdnsStatements = []string{
	// One traceroute of one host in a /24. target_kind: visitor, gateway (.1) or random.
	// hops is the full path, [{"ttl": 1, "ip": "192.0.2.1", "rtt_ms": 0.4}, ...], with a
	// null ip for a hop that did not answer. The two newest per (prefix, target_kind) are kept.
	`CREATE TABLE IF NOT EXISTS public.network_traces (
		prefix cidr NOT NULL,
		target_kind text NOT NULL,
		target inet NOT NULL,
		traced_at timestamptz NOT NULL DEFAULT now(),
		hops jsonb NOT NULL,
		PRIMARY KEY (prefix, target_kind, traced_at)
	)`,
	`CREATE INDEX IF NOT EXISTS network_traces_traced_at_idx ON public.network_traces (traced_at)`,
	// candidates: the IPs of the trace that resolve-names and locate look at (the target,
	// then the last quarter of the public hops, closest first), so they never read hops.
	// NULL for rows written before the column was added, until resolve-ips fills them.
	// network_traces has one writer and no other reader, so this ALTER locks nobody.
	`ALTER TABLE public.network_traces ADD COLUMN IF NOT EXISTS candidates inet[]`,
	// The rows still to fill, for the one-time backfill; empty afterwards.
	`CREATE INDEX IF NOT EXISTS network_traces_no_candidates_idx ON public.network_traces (traced_at) WHERE candidates IS NULL`,
	// hop_ips: every public IPv4 hop of the path that answered (the target left out, each IP
	// once, path order), so resolve-names and the rule learner can name all hops without
	// reading hops. NULL for rows written before the column was added, until resolve-names
	// fills them once. locate never reads it.
	`ALTER TABLE public.network_traces ADD COLUMN IF NOT EXISTS hop_ips inet[]`,
	`CREATE INDEX IF NOT EXISTS network_traces_no_hop_ips_idx ON public.network_traces (traced_at) WHERE hop_ips IS NULL`,
	// The traces that name an IP among their candidates, so resolve-names finds whether a failed
	// name still matters by looking up the IP, not by sorting every trace of the window.
	noTimeout + `CREATE INDEX IF NOT EXISTS network_traces_candidates_idx ON public.network_traces USING gin (candidates)`,
	// The schedule of one traced /24 (resolve-ips is the only writer). status: silent (no hop
	// answered in the newest traces), unmatched (hops answered, no city) or located;
	// attempts: consecutive traces with the same non-located status (0 for located);
	// next_trace_at: when the /24 is traced again, NULL = only when a visitor comes again;
	// located_at: when the /24 was located (NULL until then).
	`CREATE TABLE IF NOT EXISTS public.traced_networks (
		prefix cidr PRIMARY KEY,
		status text NOT NULL,
		attempts integer NOT NULL DEFAULT 0,
		last_traced_at timestamptz NOT NULL,
		next_trace_at timestamptz,
		located_at timestamptz
	)`,
	`CREATE INDEX IF NOT EXISTS traced_networks_next_trace_at_idx ON public.traced_networks (next_trace_at) WHERE next_trace_at IS NOT NULL`,
	// The PTR name of one IP (a hop or a target). status: ok, not_found, or error;
	// ptr is NULL unless the status is ok.
	`CREATE TABLE IF NOT EXISTS public.ip_ptr_names (
		ip inet PRIMARY KEY,
		ptr text,
		status text NOT NULL,
		resolved_at timestamptz NOT NULL DEFAULT now()
	)`,
	`CREATE INDEX IF NOT EXISTS ip_ptr_names_resolved_at_idx ON public.ip_ptr_names (resolved_at)`,
	// tried_at: the last lookup of the IP, whatever came of it (an error never replaces an ok or
	// not_found answer, so resolved_at stays old; tried_at tells the refresh it was just tried).
	// NULL for rows written before the column was added. resolve-ips is its only writer.
	`ALTER TABLE public.ip_ptr_names ADD COLUMN IF NOT EXISTS tried_at timestamptz`,
	// error_count: failed lookups in a row (an error adds one, any ok or not_found answer resets it
	// to 0); resolve-names waits 1, 2, then 7 days after them. NULL or 0 in older rows.
	`ALTER TABLE public.ip_ptr_names ADD COLUMN IF NOT EXISTS error_count integer`,
	`CREATE INDEX IF NOT EXISTS ip_ptr_names_due_error_idx ON public.ip_ptr_names (COALESCE(tried_at, resolved_at), error_count) WHERE error_count > 0 OR (status = 'error' AND error_count IS NULL)`,
	// One located prefix. scope: traced (a /24 a trace located), wide (an announced
	// prefix, never wider than /16, that the traced /24s voted for) or named (a /24 of
	// customer_name_networks whose customer PTR names decode to one city; volatile, never
	// sticky, same_asn NULL). A /24 can be in several scopes, hence the key. router_*, rule_name and same_asn describe a traced
	// row's winning router (same_asn is NULL when the target's ASN was unknown) and are NULL
	// for a wide row.
	`CREATE TABLE IF NOT EXISTS public.rdns_geo_layer (
		prefix cidr NOT NULL,
		scope text NOT NULL,
		country text NOT NULL,
		city text NOT NULL,
		router_ip inet,
		router_ptr text,
		rule_name text,
		same_asn boolean,
		located_at timestamptz NOT NULL DEFAULT now(),
		PRIMARY KEY (scope, prefix)
	)`,
	// method: how the row was found. Traced rows: rdns_rule (a legacy rule matched the router's
	// PTR name; sticky and located) or candidate_rule (a learned candidate rule matched the target's
	// or a router's name; recomputed every rebuild, never makes the /24 located). Wide rows: rdns_rule when at least one vote for the city came from a rule,
	// else candidate_rule when a learned candidate voted, else mmdb_hop (every vote came
	// from a router hop in our own published ip2geo MMDB). The vote columns count votes
	// for the winning city; candidate_votes is zero for traced and pre-migration rows.
	// rule_votes and mmdb_votes are NULL for traced and pre-migration rows.
	// resolve-ips is the only writer of this
	// table; build-geo-data reads it, so the ALTER waits for a running read at most and
	// resolve-ips runs it once per run (first task only), not in every task.
	`ALTER TABLE public.rdns_geo_layer ADD COLUMN IF NOT EXISTS method text, ADD COLUMN IF NOT EXISTS rule_votes integer, ADD COLUMN IF NOT EXISTS mmdb_votes integer, ADD COLUMN IF NOT EXISTS candidate_votes integer NOT NULL DEFAULT 0`,
	// The routers of the traced rows, looked up by IP (resolve-names, retries of failed names).
	noTimeout + `CREATE INDEX IF NOT EXISTS rdns_geo_layer_traced_router_idx ON public.rdns_geo_layer (router_ip) WHERE scope = 'traced'`,
	// The /24s of the gap (a country but no city in our ip2geo MMDB) whose customer addresses
	// were sampled and had a PTR name: hosts are the sampled IPs that have an ok name and names
	// their PTR names, in the same order (a /24 with no name has no row; the names are not in
	// ip_ptr_names). learn-rdns-rules learns from those names (country is theirs), and locate gives
	// a /24 whose names decode to one city a row of scope named in rdns_geo_layer. resolve-ips
	// (sample-names) is the only writer; a /24 is sampled again every 180 days and rows older than
	// 200 days are deleted.
	`CREATE TABLE IF NOT EXISTS public.customer_name_networks (
		prefix cidr PRIMARY KEY,
		country text NOT NULL,
		hosts inet[] NOT NULL,
		names text[] NOT NULL,
		sampled_at timestamptz NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS customer_name_networks_sampled_at_idx ON public.customer_name_networks (sampled_at)`,
}

// noTimeout goes before a statement that builds an index on a big table: the first build reads the
// whole table and must not be cancelled by the role's statement timeout. The wait for the table's
// lock stays bounded (lock_timeout). SET LOCAL lasts only for this one Exec (a statement list runs
// as one implicit transaction), so the session keeps its own settings.
const noTimeout = `SET LOCAL statement_timeout = 0; SET LOCAL lock_timeout = '2min'; `

// statements are the tables the ASN workflows write (Ensure). geo_eval,
// geofeed_urls and the resolve-ips tables are not here: only their own writers create them
// (EnsureGeoEval, EnsureGeofeedURLs, EnsureVisitorIPs, EnsureRDNS), so no other workflow takes locks on them.
var statements = []string{
	`CREATE TABLE IF NOT EXISTS public.asn (
		asn BIGINT PRIMARY KEY,
		handle TEXT,
		organization TEXT,
		organization_slug TEXT,
		country TEXT,
		ip_amount NUMERIC,
		ipv4_amount NUMERIC,
		ipv6_amount NUMERIC,
		json TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asn_ipv4_amount ON public.asn (ipv4_amount)`,
	`CREATE INDEX IF NOT EXISTS idx_asn_ipv6_amount ON public.asn (ipv6_amount)`,
	`CREATE INDEX IF NOT EXISTS idx_asn_org_trim ON public.asn (TRIM(organization))`,
	`CREATE INDEX IF NOT EXISTS idx_asn_org_slug ON public.asn (organization_slug)`,
	`CREATE INDEX IF NOT EXISTS idx_asn_country_trim ON public.asn (TRIM(country))`,
	// seen_at: when a build-asn-data run last stamped the ASN as found in the source (at once
	// when the row is inserted or changed, otherwise at most once a day: up to about a day before
	// the last run that saw it). Rows are never deleted, so this tells current ASNs from old ones;
	// NULL for rows written before the column was added.
	`ALTER TABLE public.asn ADD COLUMN IF NOT EXISTS seen_at TIMESTAMPTZ`,
	// The newest seen_at is the version of the table for its readers (locate's fingerprint, the
	// caches of the risk build and of locate's announced prefixes): read from this index, not the rows.
	noTimeout + `CREATE INDEX IF NOT EXISTS idx_asn_seen_at ON public.asn (seen_at)`,
	`CREATE TABLE IF NOT EXISTS public.asn_domain (
		asn BIGINT PRIMARY KEY,
		domain TEXT
	)`,
	// source: 'pdb' or 'rdap'; NULL for rows written before sources were tracked.
	`ALTER TABLE public.asn_domain ADD COLUMN IF NOT EXISTS source TEXT`,
	`ALTER TABLE public.asn_domain ADD COLUMN IF NOT EXISTS checked_at TIMESTAMPTZ`,
	// failed_at: last RDAP lookup that failed temporarily; retried after a pause.
	`ALTER TABLE public.asn_domain ADD COLUMN IF NOT EXISTS failed_at TIMESTAMPTZ`,
	`CREATE TABLE IF NOT EXISTS public.asn_geo_pdb (
		asn BIGINT PRIMARY KEY,
		country TEXT,
		city TEXT,
		dominance DOUBLE PRECISION,
		domain TEXT
	)`,
	// The network's own "scope" and "type" in PeeringDB; NULL for rows written
	// before the columns were added, until the next sync-peeringdb run.
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS info_scope TEXT`,
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS info_type TEXT`,
	// Facilities (netfac) only, no exchanges: fac_count is how many the network
	// has; fac_city and fac_country are set only when all of them are in one city.
	// NULL for rows written before the columns were added.
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS fac_count INTEGER`,
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS fac_city TEXT`,
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS fac_country TEXT`,
	// The network's PeeringDB organization's own city, country and state (not the presence
	// city above); build-geo-data uses them for access ISPs. NULL until the next sync-peeringdb run.
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS org_city TEXT`,
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS org_country TEXT`,
	`ALTER TABLE public.asn_geo_pdb ADD COLUMN IF NOT EXISTS org_state TEXT`,
	// Peering LAN prefixes of internet exchanges with the exchange's country and
	// city; sync-peeringdb replaces them together with asn_geo_pdb.
	`CREATE TABLE IF NOT EXISTS public.geo_ix_pdb (
		prefix TEXT PRIMARY KEY,
		ix_id BIGINT,
		country TEXT,
		city TEXT
	)`,
}

// EnsureGeoEval creates public.geo_eval only. build-geo-data uses it instead of
// Ensure: it reads the other tables, and the ALTER TABLE statements in Ensure
// take an ACCESS EXCLUSIVE lock on them even when the column exists, which
// would make a reader block (or be blocked by) the writers.
func EnsureGeoEval(ctx context.Context, db Execer) error {
	if _, err := db.Exec(ctx, geoEvalStatement); err != nil {
		return fmt.Errorf("ensure schema: %w", err)
	}
	return nil
}

// EnsureGeofeedURLs creates public.geofeed_urls only. sync-geofeeds uses it
// instead of Ensure: it writes no other table.
func EnsureGeofeedURLs(ctx context.Context, db Execer) error {
	for _, stmt := range geofeedURLsStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// EnsureVisitorIPs creates public.visitor_ips only (see visitorIPsStatement).
func EnsureVisitorIPs(ctx context.Context, db Execer) error {
	if _, err := db.Exec(ctx, visitorIPsStatement); err != nil {
		return fmt.Errorf("ensure schema: %w", err)
	}
	return nil
}

// mlabStatements create public.mlab_hop_names (EnsureMLab). import-mlab is the only writer:
// the PTR name of each router hop IP of the M-Lab pairs file (status ok, not_found or error);
// learn-rdns-rules reads the ok names. Rows whose IP left the pairs file are deleted after 200 days.
var mlabStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.mlab_hop_names (
		ip inet PRIMARY KEY,
		ptr text NOT NULL DEFAULT '',
		status text NOT NULL,
		resolved_at timestamptz NOT NULL
	)`,
}

// EnsureMLab creates public.mlab_hop_names only. import-mlab runs it once, at the start of
// its resolve-names task (CREATE TABLE IF NOT EXISTS, no ALTER).
func EnsureMLab(ctx context.Context, db Execer) error {
	for _, stmt := range mlabStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// torStatements create public.tor_relays (EnsureTor). sync-tor is the only writer: one row per
// public Tor relay address of the Onionoo list, with the list times it was last seen at and last
// seen as an exit. build-risk-data reads it. Rows not seen for 90 days are deleted.
var torStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.tor_relays (
		ip inet PRIMARY KEY,
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL,
		exit_seen_at timestamptz
	)`,
}

// EnsureTor creates public.tor_relays only. sync-tor runs it once, at the start of its task
// (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureTor(ctx context.Context, db Execer) error {
	for _, stmt := range torStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// vpnStatements create public.vpn_addresses (EnsureVPN). sync-vpn is the only writer: one row per
// prefix of the public VPN lists and provider (an empty provider is an X4BNet range), with the
// run times it was first and last seen at. build-risk-data reads it. Rows not seen for 90 days
// are deleted.
var vpnStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.vpn_addresses (
		prefix cidr NOT NULL,
		provider text NOT NULL DEFAULT '',
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL,
		PRIMARY KEY (prefix, provider)
	)`,
}

// EnsureVPN creates public.vpn_addresses only. sync-vpn runs it once, at the start of its task
// (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureVPN(ctx context.Context, db Execer) error {
	for _, stmt := range vpnStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// attackerStatements create public.attacker_ips (EnsureAttackers). sync-ipsum is the only writer:
// one row per public IPv4 address that 3 or more public blocklists name (stamparm/ipsum), with the
// number of lists and the run times it was first and last seen at. build-risk-data reads it. Rows
// not seen for 90 days are deleted.
var attackerStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.attacker_ips (
		ip inet PRIMARY KEY,
		lists smallint NOT NULL,
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL
	)`,
}

// EnsureAttackers creates public.attacker_ips only. sync-ipsum runs it once, at the start of its
// task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureAttackers(ctx context.Context, db Execer) error {
	for _, stmt := range attackerStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// openProxyStatements create public.open_proxy_ips (EnsureOpenProxies). sync-proxies is the only
// writer: one row per public IPv4 address that at least one public list of working open proxies
// names, with the number of sources that list it in the last run and the run times it was first and
// last seen at. build-risk-data reads it. Rows not seen for 30 days are deleted.
var openProxyStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.open_proxy_ips (
		ip inet PRIMARY KEY,
		lists smallint NOT NULL,
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL
	)`,
}

// EnsureOpenProxies creates public.open_proxy_ips only. sync-proxies runs it once, at the start of
// its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureOpenProxies(ctx context.Context, db Execer) error {
	for _, stmt := range openProxyStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// forumSpamStatements create public.forum_spam_ips (EnsureForumSpam). sync-forum-spam is the only
// writer: one row per public address that StopForumSpam lists for forum or blog spam in the last
// 30 days, with the number of reports and the times of the first report we saw and the last one.
// The file is the whole 30-day list, so each run replaces the table. build-risk-data reads it.
var forumSpamStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.forum_spam_ips (
		ip inet PRIMARY KEY,
		reports integer NOT NULL,
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL
	)`,
}

// EnsureForumSpam creates public.forum_spam_ips only. sync-forum-spam runs it once, at the start
// of its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureForumSpam(ctx context.Context, db Execer) error {
	for _, stmt := range forumSpamStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// c2FeedStatements create public.c2_feed_servers (EnsureC2Feeds). sync-c2-feeds is the only writer:
// one row per botnet command-and-control address and feed (ViriBack, C2IntelFeeds), with the
// malware family when the feed gives one and the times it was first and last seen at (the feed's
// own date when it has one). build-risk-data reads it. Rows not seen for 90 days are deleted.
var c2FeedStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.c2_feed_servers (
		ip inet NOT NULL,
		source text NOT NULL,
		family text NOT NULL DEFAULT '',
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL,
		PRIMARY KEY (ip, source)
	)`,
}

// EnsureC2Feeds creates public.c2_feed_servers only. sync-c2-feeds runs it once, at the start of
// its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureC2Feeds(ctx context.Context, db Execer) error {
	for _, stmt := range c2FeedStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// botnetC2Statements create public.botnet_c2_servers (EnsureBotnetC2). sync-threatfox is the only
// writer: the botnet command-and-control addresses of the abuse.ch ThreatFox export, replaced as
// a whole each run. build-risk-data reads it.
var botnetC2Statements = []string{
	`CREATE TABLE IF NOT EXISTS public.botnet_c2_servers (
		ip inet PRIMARY KEY,
		malware text,
		confidence smallint NOT NULL,
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL
	)`,
}

// EnsureBotnetC2 creates public.botnet_c2_servers only. sync-threatfox runs it once, at the start
// of its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureBotnetC2(ctx context.Context, db Execer) error {
	for _, stmt := range botnetC2Statements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// honeypotStatements create public.honeypot_hits (EnsureHoneypotHits). sync-honeypots is the only
// writer: per source (a feed's host name) the current window of trap hits, replaced as a whole.
// build-risk-data reads it.
var honeypotStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.honeypot_hits (
		ip inet NOT NULL,
		source text NOT NULL,
		hits integer NOT NULL,
		paths text[],
		first_seen_at timestamptz NOT NULL,
		last_seen_at timestamptz NOT NULL,
		PRIMARY KEY (ip, source)
	)`,
}

// EnsureHoneypotHits creates public.honeypot_hits only. sync-honeypots runs it once, at the start
// of its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureHoneypotHits(ctx context.Context, db Execer) error {
	for _, stmt := range honeypotStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// locationFixesStatements create public.location_fixes (EnsureLocationFixes). sync-location-fixes
// is the only writer: the visitors' own location reports, one row per stream id of the site,
// kept (no prune yet). Only the network of a reporter is stored, never an address.
var locationFixesStatements = []string{
	`CREATE TABLE IF NOT EXISTS public.location_fixes (
		stream_id text PRIMARY KEY,
		source text NOT NULL,
		prefix cidr NOT NULL,
		own boolean NOT NULL,
		lat numeric(5,2),
		lon numeric(6,2),
		accuracy_m integer,
		country text,
		city text,
		note text,
		geo_country text,
		geo_city text,
		asn bigint,
		risk_flags text[],
		reported_at timestamptz NOT NULL,
		stored_at timestamptz NOT NULL DEFAULT now()
	)`,
}

// EnsureLocationFixes creates public.location_fixes only. sync-location-fixes runs it once, at the
// start of its task (CREATE TABLE IF NOT EXISTS, no ALTER); it is not part of Ensure.
func EnsureLocationFixes(ctx context.Context, db Execer) error {
	for _, stmt := range locationFixesStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// EnsureRDNS creates public.network_traces, public.traced_networks, public.ip_ptr_names and
// public.rdns_geo_layer, the tables resolve-ips writes, and adds the
// network_traces.candidates and hop_ips columns and the method and vote columns of rdns_geo_layer.
// resolve-ips uses it (with EnsureVisitorIPs) instead of Ensure, once per run: its
// first task runs it (ALTER TABLE takes an ACCESS EXCLUSIVE lock even when the column exists).
func EnsureRDNS(ctx context.Context, db Execer) error {
	for _, stmt := range rdnsStatements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}

// Ensure creates the missing tables, indexes, and columns of the ASN tables
// (asn, asn_domain, asn_geo_pdb, geo_ix_pdb). It is safe to run every time.
// Workflows call it only when they write one of these tables.
func Ensure(ctx context.Context, db Execer) error {
	for _, stmt := range statements {
		if _, err := db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	return nil
}
