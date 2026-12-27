#!/usr/bin/env bash
# Run on the worker VM (see README.md):  sudo bash pack.sh include|exclude
# include|exclude is about the layers 65-rdns, 67-rdns-names, 75-location-fixes (and, with
# exclude, also the production MMDB, which has their rows merged in). Read-only on the state dir.
set -euo pipefail
export LC_ALL=C
choice=${1:-}
case "$choice" in include|exclude) ;; *) echo "say include or exclude" >&2; exit 1 ;; esac
state=${STATE:-/var/lib/openipdata}
tarfile=${TARFILE:-/tmp/geo-bench.tar}
owner=${SUDO_USER:?run it with sudo}
cd "$state"

# The newest finished build: its flat MMDB must be newer than every input it read.
# shellcheck disable=SC2012
mmdb=$(ls -t out/geo/*/ip2geo-openipdata-*.mmdb 2>/dev/null | head -n 1 || true)
[ -n "$mmdb" ] || { echo "no built MMDB under $state/out/geo" >&2; exit 1; }

files=()
for f in geo/layers/*.csv.gz; do
  case "${f##*/}" in
    65-rdns.csv.gz|67-rdns-names.csv.gz|75-location-fixes.csv.gz) [ "$choice" = include ] || continue ;;
  esac
  files+=("$f")
done
files+=(geo/layers/names.tsv geo/eval/cities1000.txt geo/eval/atlas-probes.csv)
for f in geo/asn-prefixes.csv.gz geo/holder-cities.csv.gz geo/org-cities.csv.gz \
         geo/speedtest-rtt.csv.gz geo/hosting-rtt.csv.gz geo/eval/allCountries.zip; do
  if [ -f "$f" ]; then files+=("$f"); else echo "NOTE: no $f (the newest build did not use it)"; fi
done
[ "$choice" = exclude ] || files+=("$mmdb")
for f in "${files[@]}"; do
  [ -f "$f" ] && [ ! -L "$f" ] || { echo "missing or not a plain file: $f" >&2; exit 1; }
done

unfinished() {
  find geo/layers geo/asn-prefixes.csv.gz geo/holder-cities.csv.gz geo/org-cities.csv.gz \
    geo/speedtest-rtt.csv.gz geo/hosting-rtt.csv.gz -newer "$mmdb" -print 2>/dev/null || true
}
if [ -n "$(unfinished)" ]; then
  echo "inputs are newer than $mmdb: a build is running or failed; try after it finishes" >&2
  exit 1
fi
before=$(ls -l --time-style=full-iso "${files[@]}" "$mmdb")

rm -f "$tarfile"
umask 077
tar -cf "$tarfile" -- "${files[@]}"
if [ -n "$(unfinished)" ] || [ "$before" != "$(ls -l --time-style=full-iso "${files[@]}" "$mmdb")" ]; then
  rm -f "$tarfile"
  echo "a build changed the files while packing; run again later" >&2
  exit 1
fi
chown "$owner" "$tarfile"
echo "newest build: $mmdb"
printf '  %s\n' "${files[@]}"
ls -lh "$tarfile"
