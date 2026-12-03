# M-Lab export (manual BigQuery steps)

Moved from `README.md`. Code comments refer to "Hop export" and "Reply-time export"; both are here.

## Hop export

Run this query in the BigQuery console (project `measurement-lab`; the owner's Google account is in the M-Lab Discuss group, which makes the query free). The window to use is the last 90 days, run as three queries of 30 days each (about 18M rows and 0.5 GB per 30-day window; one 90-day result is too large for the single file BigQuery saves to Google Drive). Change only the two dates in the `WHERE` line; for example `2026-09-03` to `2026-10-02`, `2026-10-03` to `2026-11-01` and `2026-11-02` to `2026-12-01`. Use one 90-day window per export: the import replaces the last one.

```sql
SELECT
  REGEXP_EXTRACT(raw.Tracelb.dst, r'^(\d+\.\d+\.\d+)\.') AS client24,
  hop.addr AS hop_ip,
  MIN(ARRAY_LENGTH(raw.Tracelb.nodes) - 1 - pos) AS from_end,
  COUNT(*) AS traces
FROM `measurement-lab.ndt_raw.scamper1`,
     UNNEST(raw.Tracelb.nodes) AS hop WITH OFFSET AS pos
WHERE date BETWEEN '2026-09-03' AND '2026-10-02'
  AND STRPOS(raw.Tracelb.dst, ':') = 0
  AND pos >= ARRAY_LENGTH(raw.Tracelb.nodes) - 3
  AND hop.addr != raw.Tracelb.dst
  AND hop.addr != '*'
GROUP BY client24, hop_ip
HAVING client24 IS NOT NULL
```

1. For each of the three windows save the result: "Save results" -> CSV (Google Drive), then download the file from Drive (`w1.csv`, `w2.csv`, `w3.csv`).
2. Join them into one gzipped file with one header line (the import merges repeated (client /24, hop) pairs itself: smallest `from_end`, traces added):

   ```bash
   { head -n 1 w1.csv; tail -q -n +2 w1.csv w2.csv w3.csv; } | gzip > mlab-2026-12.csv.gz
   ```

3. Copy it to the worker VM into the inbox, owned by the `openipdata` user:

   ```bash
   scp mlab-2026-12.csv.gz vm:/tmp/mlab.csv.gz
   ssh vm 'sudo install -d -o openipdata -g openipdata -m 0750 /var/lib/openipdata/mlab/inbox &&
           sudo install -o openipdata -g openipdata -m 0640 /tmp/mlab.csv.gz /var/lib/openipdata/mlab/inbox/mlab-2026-12.csv.gz && rm /tmp/mlab.csv.gz'
   ```

4. Start `import-mlab` in Hatchet (input `{}` takes the newest file of the inbox, or `{"file": "mlab-2026-12.csv.gz"}`), or run `sudo -u openipdata openipdata-worker run-mlab` on the VM (it needs the env file: `PGSQL` and `R2`).
5. The name lookups (`resolve-names`) of the first 90-day import may stop at their 3-hour budget; the next import looks up the hops left. The next `build-geo-data` run uses the layer. The layer is used for 45 days; export again about once a month.

## Reply-time export

Use a 90-day window (the RTT city check needs it: measured +57 net right probes against +28 for 21 days). It is about 5.5M rows and 270 MB (a 21-day one was about 3M rows and 150 MB). Only client /24s within 30 ms of a server are exported. Change only the two dates.

```sql
SELECT
  REGEXP_EXTRACT(raw.ClientIP, r'^(\d+\.\d+\.\d+)\.') AS client24,
  server.Site AS site,
  ANY_VALUE(server.Geo.CountryCode) AS site_country,
  ANY_VALUE(server.Geo.City) AS site_city,
  COUNT(*) AS tests,
  COUNT(DISTINCT raw.ClientIP) AS ips,
  ROUND(MIN(a.MinRTT), 2) AS min_rtt,
  ROUND(APPROX_QUANTILES(a.MinRTT, 10)[OFFSET(1)], 2) AS p10_rtt,
  ROUND(APPROX_QUANTILES(a.MinRTT, 10)[OFFSET(5)], 2) AS median_rtt
FROM `measurement-lab.ndt.ndt7_union`
WHERE date BETWEEN '2026-08-22' AND '2026-11-19'
  AND STRPOS(raw.ClientIP, ':') = 0
  AND a.MinRTT > 0
GROUP BY client24, site
HAVING client24 IS NOT NULL AND min_rtt <= 30
```

The table `ndt7_union` adds to M-Lab's own servers a second fleet of servers that outside operators run ("host-managed"), which gives many more client /24s. The column `site` (the server's name, `server.Site AS site`) tells the two apart: M-Lab's own sites are three letters, two digits and an optional letter (`lga03`, `ams10a`); host-managed servers are three letters and an AS number of three or more digits (`pvh1916`, `fra396982`). For M-Lab's own sites the task uses the export's `site_country` and `site_city`. For a host-managed server those two columns are an IP geolocation of the server and are ignored; the three letters of its name are the airport code the operator declared, and the server is placed at that airport (see the task table). An export without the `site` column still works: every row then uses its country and city. On a real 90-day export (7.43M rows) the host-managed fleet is 83 sites (1.94M rows) under 67 airport codes, against 152 M-Lab sites (5.43M rows); its own labels were more than 100 km from the airport city for 13 of the 83. Adding it took the layer from 726,472 to 810,760 rows (server cities 79 -> 129, none lost) and the reply-time file from 3,026,971 to 4,087,745 rows. The place is the operator's declared airport code; a server that is not where its code says is misplaced, and nothing checks that.

1. Save the result as for the hop export: "Save results" -> CSV (Google Drive), then download the file from Drive.
2. Copy it to the worker VM into the sites inbox, owned by the `openipdata` user:

   ```bash
   scp bq-results-*.csv vm:/tmp/mlab-sites.csv
   ssh vm 'sudo install -d -o openipdata -g openipdata -m 0750 /var/lib/openipdata/mlab/sites-inbox &&
           sudo install -o openipdata -g openipdata -m 0640 /tmp/mlab-sites.csv /var/lib/openipdata/mlab/sites-inbox/mlab-sites-2026-11.csv && rm /tmp/mlab-sites.csv'
   ```

   Gzip is fine too (`mlab-sites-2026-11.csv.gz`).
3. Start `import-mlab-sites` in Hatchet (input `{}` takes the newest file of the sites inbox, or `{"file": "mlab-sites-2026-11.csv"}`), or run `sudo -u openipdata openipdata-worker run-mlab -sites` on the VM (it needs only the `R2` setting in the env file; it also downloads GeoNames and, for host-managed servers, the airport table).
4. The next `build-geo-data` run uses the layer. It is used for 45 days after the upload of a new export (running it again on the same file does not renew that date); export again about once a month, together with the hop export.
