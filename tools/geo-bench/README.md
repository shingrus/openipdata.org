# Geo bench

Rebuilds a production `build-geo-data` run on your own machine and scores variants without a layer
or a guess input against RIPE Atlas: per probe, what each variant gets right that `base` does not
(+) and what it loses (-). Run by hand; needs Go, bash, git and Python 3.

The work folder is `$GEO_BENCH` (default `~/openipdata-tests/geo-bench`), with `input/`, `out/` and
`bin/`. It stays outside the repository: inputs and outputs are never committed.

## 1. Pack on the worker VM

```sh
scp tools/geo-bench/pack.sh VM:/tmp/pack.sh
ssh -t VM sudo bash /tmp/pack.sh include    # or exclude
```

It packs the inputs of the newest finished build into `/tmp/geo-bench.tar`: the layers, `names.tsv`,
the guess, RTT and ping files, the GeoNames files, the Atlas probes and the production MMDB. It only
reads the state directory and refuses to run while a build is running or has failed.

`65-rdns` (from traces of visitors' networks), `75-location-fixes` (from visitors' location reports)
and the production MMDB (which contains both) hold visitor-derived /24 (IPv6 /48) rows. So the choice
is required: `include` gives an exact bench; `exclude` leaves out these three and `67-rdns-names`,
so scores are not production's and there is no `prod` line.

## 2. Copy and unpack

Unpack into an empty `input/`, so that no file of an earlier tar stays.

```sh
W=~/openipdata-tests/geo-bench
mkdir -p "$W/input" "$W/tar"
scp VM:/tmp/geo-bench.tar "$W/tar/" && tar -xf "$W/tar/geo-bench.tar" -C "$W/input"
ssh VM rm /tmp/geo-bench.tar /tmp/pack.sh
```

## 3. Build and compare

```sh
tools/geo-bench/build.sh compile    # again after a change of mmdbbuilder
tools/geo-bench/build.sh base no-arin-layer=37-whois-arin no-holders=holders no-arin=37-whois-arin,holders
```

A variant is `name=drop1,drop2`. A drop is a layer file name without `.csv.gz` (not `10-rir`) or one
of `asn-main`, `holders`, `org-cities`, `speedtest-rtt`, `hosting-rtt`, `geonames-all`. As in
production, without `asn-main` there is also no `holders` and no `org-cities`. Run `base` with the
others: they are compared with it. The drop `keep-narrow` switches that builder rule off.

`out/<variant>/` holds the MMDB, `args.txt`, `build.log`, `eval.json`, `lookup.txt` and `diff.tsv`
(every probe that changed, with both cities and layers). With the production MMDB in the input, the
`prod` line must show `+0 / -0`; if not, find out why (another code version, a build without
GeoNames) before trusting any other line.

## Limits

- Direct effect only: a layer made earlier with our published database (`36-mlab`,
  `36-same-router`, possibly `65-rdns`) keeps what it took from the data you drop.
- No holdout score.
- Third-party geo databases are never an input and are not compared here.
