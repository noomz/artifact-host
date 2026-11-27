#!/bin/sh
# Publish probe: times POST /v1/sites of one 200-file tar, republished to one
# site, and prints n, p50, p90, min and max in milliseconds.
# Usage: ARTIFACT_HOST_URL=... ARTIFACT_HOST_TOKEN=... scripts/publish-probe.sh [runs]
set -eu
runs=${1:-40}
url=${ARTIFACT_HOST_URL:?set ARTIFACT_HOST_URL}
token=${ARTIFACT_HOST_TOKEN:?set ARTIFACT_HOST_TOKEN}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/site"
printf '<h1>probe</h1>' >"$work/site/index.html"
i=1
while [ "$i" -lt 200 ]; do
	head -c 3072 /dev/urandom | base64 >"$work/site/f$i.txt"
	i=$((i + 1))
done
# COPYFILE_DISABLE stops macOS tar adding ._ AppleDouble entries, which fail the
# UTF-8 check on .txt files.
COPYFILE_DISABLE=1 tar -C "$work/site" -cf "$work/site.tar" .
site=$(curl -sS -f -X POST -H "Authorization: Bearer $token" -H "Visibility: public" \
	--data-binary @"$work/site.tar" "$url/v1/sites" | sed -n 's/.*"id":"\([0-9a-f]*\)".*/\1/p')
[ -n "$site" ] || { echo "first publish failed" >&2; exit 1; }
# Two warm-up runs, then the timed runs.
i=0
while [ "$i" -lt $((runs + 2)) ]; do
	t=$(curl -sS -f -o /dev/null -w '%{time_total}' -X POST -H "Authorization: Bearer $token" \
		-H "Site-Id: $site" --data-binary @"$work/site.tar" "$url/v1/sites")
	[ "$i" -ge 2 ] && echo "$t" >>"$work/times"
	i=$((i + 1))
done
sort -n "$work/times" | awk -v site="$site" '{ v[NR] = $1 * 1000 }
END { printf "site=%s n=%d p50=%.1fms p90=%.1fms min=%.1fms max=%.1fms\n", site, NR, v[int((NR + 1) / 2)], v[int(NR * 0.9 + 0.5)], v[1], v[NR] }'
