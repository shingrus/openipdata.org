#!/usr/bin/env bash
# Local bench of build-geo-data: mmdbbuilder geo with the arguments of hatchet/geo/pipeline.go,
# then mmdbbuilder eval against RIPE Atlas. Usage (see README.md):
#   build.sh compile                 build bin/mmdbbuilder from this repository
#   build.sh base [NAME=DROP,...]    build the variants; DROP is a layer file without .csv.gz,
#                                    or asn-main, holders, org-cities, speedtest-rtt, hosting-rtt,
#                                    geonames-all, keep-narrow (that rule of the builder off)
# Everything is kept in a work folder outside the repository: $GEO_BENCH, by default
# $HOME/openipdata-tests/geo-bench, with input/ (the unpacked tar), out/ and bin/.
# Overrides: INPUT=dir, OUT=dir, REPO=dir (the code that compile builds).
set -euo pipefail
export LC_ALL=C

die() { echo "build.sh: $*" >&2; exit 1; }

# physical prints the absolute path, symlinks resolved, of a folder that may not exist yet.
physical() {
  local p=$1 rest=""
  case "$p" in /*) ;; *) p=$PWD/$p ;; esac
  while [ ! -d "$p" ]; do
    rest=/${p##*/}$rest
    p=${p%/*}
    [ -n "$p" ] || p=/
  done
  case "$rest/" in */../*|*/./*) die "no . or .. in a folder that does not exist yet: $1" ;; esac
  p=$(cd "$p" && pwd -P)
  echo "${p%/}$rest"
}

# git_dir prints the repository (shared by all its worktrees) that holds a folder, if any.
git_dir() {
  local p=$1
  while [ ! -d "$p" ]; do p=${p%/*}; [ -n "$p" ] || p=/; done
  git -C "$p" rev-parse --path-format=absolute --git-common-dir 2>/dev/null || true
}

bench=$(cd "$(dirname "$0")" && pwd -P)
own=$(cd "$bench/../.." && pwd -P)
repo=$(physical "${REPO:-$own}")
work=$(physical "${GEO_BENCH:-$HOME/openipdata-tests/geo-bench}")
input=$(physical "${INPUT:-$work/input}")
out=$(physical "${OUT:-$work/out}")
bin=$(physical "$work/bin")/mmdbbuilder

# Inputs and outputs hold data that must never be committed.
own_git=$(git_dir "$own")
for d in "$work" "$input" "$out" "${bin%/*}"; do
  case "$d/" in "$own"/*|"$repo"/*) die "$d is inside the repository" ;; esac
  [ -z "$own_git" ] || [ "$(git_dir "$d")" != "$own_git" ] || die "$d is inside the repository"
done

compile() {
  mkdir -p "${bin%/*}"
  (cd "$repo/mmdbbuilder" && GOFLAGS=-mod=readonly go build -o "$bin" .)
  local commit dirty=""
  commit=$(git -C "$repo" rev-parse --short HEAD)
  [ -z "$(git -C "$repo" status --porcelain -- mmdbbuilder)" ] || dirty=" (mmdbbuilder has uncommitted changes)"
  echo "$commit$dirty" > "${bin%/*}/commit.txt"
  echo "built $bin at $commit$dirty"
}

# Kept equal by hand with hatchet/geo/pipeline.go: rule_of with layerRules, the argument list of
# build_one with BuildMMDB and geoArgs (and holderArgs, orgCityArgs: both need the ASN prefixes).
rule_of() {
  case "$1" in
    40-hosting.csv.gz) echo -first-country ;;
    60-whois.csv.gz|68-cloud-regions.csv.gz|70-geofeeds.csv.gz) echo -within-first ;;
    25-bgp.csv.gz|30-pdb.csv.gz|35-rdns-wide.csv.gz|35-speedtest-site.csv.gz|36-mlab.csv.gz|\
    36-same-router.csv.gz|37-whois-arin.csv.gz|37-whois-text.csv.gz|38-asn-geofeed.csv.gz|\
    39-github-geofeeds.csv.gz|65-rdns.csv.gz|67-rdns-names.csv.gz|75-location-fixes.csv.gz) echo -same-country ;;
    *) echo "" ;;
  esac
}

# The inputs of "mmdbbuilder geo" that are not layers and can be dropped: name and file under geo/.
extras="asn-main:asn-prefixes.csv.gz holders:holder-cities.csv.gz org-cities:org-cities.csv.gz
speedtest-rtt:speedtest-rtt.csv.gz hosting-rtt:hosting-rtt.csv.gz geonames-all:eval/allCountries.zip"

# drop_names prints what a variant can drop from this input folder. 10-rir must stay.
drop_names() {
  local f e
  for f in "$input"/geo/layers/*.csv.gz; do
    f=${f##*/}
    [ "$f" = 10-rir.csv.gz ] || echo "${f%.csv.gz}"
  done
  for e in $extras; do
    [ ! -f "$input/geo/${e#*:}" ] || echo "${e%%:*}"
  done
  echo keep-narrow # a rule, not a file
}

# check_variant refuses a bad "base" or "name=drop,drop" before anything is built.
check_variant() {
  local spec=$1 name=${1%%=*} d valid list
  case "$name" in ""|.|..|prod|*[!A-Za-z0-9._-]*) die "bad variant name in $spec" ;; esac
  if [ "$name" = "$spec" ]; then
    [ "$name" = base ] || die "variant $spec drops nothing: write name=drop1,drop2"
    return 0
  fi
  [ "$name" != base ] || die "base drops nothing"
  [ -n "${spec#*=}" ] || die "variant $spec drops nothing: write name=drop1,drop2"
  valid=$(drop_names)
  IFS=, read -r -a list <<< "${spec#*=}"
  for d in "${list[@]}"; do
    if [ -z "$d" ] || ! grep -qxF -- "$d" <<< "$valid"; then
      die "unknown drop '$d' in $spec; valid names in $input: ${valid//$'\n'/ }"
    fi
  done
}

# dropped and use read the drops of the variant being built.
dropped() { case ",$drops," in *",$1,"*) return 0 ;; esac; return 1; }
use() { [ -f "$2" ] && ! dropped "$1"; }

build_one() {
  local variant=${1%%=*} drops=""
  [ "$variant" = "$1" ] || drops=${1#*=}
  local geo=$input/geo dir=$out/$variant
  local layers=$geo/layers geonames=$geo/eval/cities1000.txt all=$geo/eval/allCountries.zip
  rm -rf "$dir"
  mkdir -p "$dir"

  local names=() f name
  for f in "$layers"/*.csv.gz; do
    name=${f##*/}
    dropped "${name%.csv.gz}" && continue
    names+=("$name")
  done
  [ "${names[0]}" = 10-rir.csv.gz ] || die "the layers must start with 10-rir.csv.gz"

  local args=(geo -out "$dir/ip2geo.mmdb" -names "$layers/names.tsv")
  args+=(-geonames "$geonames")
  if use geonames-all "$all"; then args+=(-geonames-all "$all"); fi
  if use asn-main "$geo/asn-prefixes.csv.gz"; then
    args+=(-asn-main "$geo/asn-prefixes.csv.gz")
    if use holders "$geo/holder-cities.csv.gz"; then args+=(-holders "$geo/holder-cities.csv.gz"); fi
    if use org-cities "$geo/org-cities.csv.gz"; then args+=(-org-cities "$geo/org-cities.csv.gz"); fi
  fi
  args+=(-fallback)
  local city=0
  if use speedtest-rtt "$geo/speedtest-rtt.csv.gz"; then
    city=1; args+=(-rtt-country "$geo/speedtest-rtt.csv.gz" -rtt-city "$geo/speedtest-rtt.csv.gz")
  fi
  if use hosting-rtt "$geo/hosting-rtt.csv.gz"; then
    city=1; args+=(-ping-country "$geo/hosting-rtt.csv.gz" -ping-city "$geo/hosting-rtt.csv.gz" -anycast "$geo/hosting-rtt.csv.gz")
  fi
  if [ "$city" = 1 ]; then args+=(-rtt-city-move 400 -rtt-city-feed 750); fi

  local flag list
  for flag in -first-country -same-country -within-first; do
    list=""
    for name in "${names[@]}"; do
      if [ "$(rule_of "$name")" = "$flag" ]; then list=${list:+$list,}$name; fi
    done
    if [ -n "$list" ]; then args+=("$flag" "$list"); fi
  done
  args+=(-kosovo)
  case " ${names[*]} " in
    *" 30-pdb.csv.gz "*)
      case " ${names[*]} " in *" 37-whois-text.csv.gz "*) args+=(-pockets 30-pdb.csv.gz:37-whois-text.csv.gz) ;; esac ;;
  esac
  if ! dropped keep-narrow; then
    case " ${names[*]} " in
      *" 30-pdb.csv.gz "*)
        case " ${names[*]} " in *" 36-mlab.csv.gz "*) args+=(-keep-narrow 30-pdb.csv.gz:36-mlab.csv.gz:20) ;; esac ;;
    esac
  fi
  for name in "${names[@]}"; do args+=("$layers/$name"); done

  printf '%s\n' "${args[@]}" > "$dir/args.txt"
  echo "== $variant: building"
  "$bin" "${args[@]}" > "$dir/build.log"
  score "$variant" "$dir/ip2geo.mmdb"
}

# score evaluates one MMDB and writes its per-probe lookups.
score() {
  local variant=$1 db=$2 dir=$out/$1
  local atlas=$input/geo/eval/atlas-probes.csv
  mkdir -p "$dir"
  "$bin" eval -db "$db" -rir "$input/geo/layers/10-rir.csv.gz" -atlas "$atlas" \
    -geonames "$input/geo/eval/cities1000.txt" > "$dir/eval.json"
  awk -F, 'NR>1 {print $1}' "$atlas" > "$dir/ips.txt"
  "$bin" lookup -db "$db" -ips "$dir/ips.txt" > "$dir/lookup.txt"
}

[ $# -gt 0 ] || die "usage: build.sh compile | base [name=drop1,drop2 ...]"
if [ "$1" = compile ]; then compile; exit 0; fi
[ -x "$bin" ] || die "run build.sh compile first"
[ -f "$input/geo/layers/10-rir.csv.gz" ] || die "no $input/geo/layers/10-rir.csv.gz (unpack the tar into $input)"
for f in layers/names.tsv eval/cities1000.txt eval/atlas-probes.csv; do
  [ -f "$input/geo/$f" ] || die "no $input/geo/$f"
done
seen=" " variants=()
for v in "$@"; do
  check_variant "$v"
  case "$seen" in *" ${v%%=*} "*) die "variant ${v%%=*} given twice" ;; esac
  seen="$seen${v%%=*} "
  variants+=("${v%%=*}")
done
for v in "$@"; do build_one "$v"; done

# The production MMDB of the same build, when the tar has it: base should answer every probe as it does.
prod=""
for f in "$input"/out/geo/*/ip2geo-openipdata-*.mmdb; do [ -f "$f" ] && prod=$f; done
if [ -n "$prod" ]; then
  score prod "$prod"
  variants+=(prod)
fi
python3 -I "$bench/compare.py" "$input/geo/eval/atlas-probes.csv" "$out" "${variants[@]}"
