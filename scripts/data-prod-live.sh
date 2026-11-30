#!/bin/bash
# Live check of site data on a deployed host over HTTPS (docs/site-data/SPEC.md
# I.data, V1-V10). It publishes the demo as a temporary owner-only site under
# the token's user with a random password and data on, logs in twice the way
# two viewers would, checks the routes and guards, then deletes the site.
#
# Usage: scripts/data-prod-live.sh
# Env: ARTIFACT_HOST_URL, ARTIFACT_HOST_TOKEN (a user token, not admin).
# Exits 1 when any check fails. Needs go, curl, and jq.
set -u
root=$(cd "$(dirname "$0")/.." && pwd)
base=${ARTIFACT_HOST_URL:?set ARTIFACT_HOST_URL}
tok=${ARTIFACT_HOST_TOKEN:?set ARTIFACT_HOST_TOKEN}
work=$(mktemp -d)
ah="$work/ah"
site=
pass=0
fail=0

cleanup() {
	if [ -n "$site" ]; then
		c=$(curl -sS -o /dev/null -w '%{http_code}' -X DELETE -H "Authorization: Bearer $tok" "$base/v1/sites/$site")
		echo "cleanup: delete site $site -> $c"
		c=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $tok" "$base/v1/sites/$site/data")
		echo "cleanup: data status after delete -> $c (want 404)"
	fi
	rm -rf "$work"
}
trap cleanup EXIT

ok() { echo "ok   $1"; pass=$((pass + 1)); }
bad() { echo "FAIL $1"; fail=$((fail + 1)); }
expect() { if [ "$2" = "$3" ]; then ok "$1 ($2)"; else bad "$1: got $2, want $3"; fi; }

(cd "$root" && go build -o "$ah" ./cmd/ah) || exit 1

out=$("$ah" publish --dir "$root/docs/site-data/demo" --visibility owner --data on \
	--name "site-data live check (temp)" --no-thumbnail) || { echo "publish failed: $out"; exit 1; }
site=$(printf '%s' "$out" | jq -r '.id // .site // empty')
[ -n "$site" ] || site=$(printf '%s' "$out" | grep -oE '[0-9a-f]{32}' | head -1)
echo "published site $site"
pw=$(head -c 18 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')
printf '%s' "$pw" | "$ah" password set "$site" --stdin >/dev/null || { echo "password set failed"; exit 1; }
origin=$("$ah" access "$site" | jq -r '.content_url' | sed 's#/*$##')
[ -n "$origin" ] && [ "$origin" != null ] || { echo "no content_url; is ARTIFACT_HOST_CONTENT_DOMAIN set?"; exit 1; }
evil="https://evil.${origin#https://*.}"

# login JAR: a password session through the real login form.
login() {
	page=$(curl -sS -c "$1" "$origin/__ah/login?next=/")
	csrf=$(printf '%s' "$page" | grep -oE 'name="csrf" value="[^"]+"' | sed 's/.*value="//; s/"$//')
	curl -sS -b "$1" -c "$1" -o /dev/null -w '%{http_code}' -H "Origin: $origin" \
		--data-urlencode "csrf=$csrf" --data-urlencode "next=/" --data-urlencode "password=$pw" "$origin/__ah/login"
}
# call JAR METHOD PATH [curl args...]: prints the status; keeps headers and body.
call() {
	jar=$1 method=$2 path=$3
	shift 3
	set -- "$@" -X "$method" -D "$work/h" -o "$work/body" -w '%{http_code}'
	[ -n "$jar" ] && set -- "$@" -b "$jar"
	curl -sS "$@" "$origin/__ah/data/$path"
}
etag() { grep -i '^etag:' "$work/h" | tr -d '\r' | cut -d' ' -f2; }

A=$work/a
B=$work/b
R=(-H "X-AH-Data: 1")
W=(-H "X-AH-Data: 1" -H "Origin: $origin" -H "Content-Type: application/json")

expect "login A" "$(login "$A")" 303
expect "login B" "$(login "$B")" 303
expect "page loads for A" "$(curl -sS -o /dev/null -w '%{http_code}' -b "$A" "$origin/")" 200
expect "no session: 404" "$(call '' GET notes "${R[@]}")" 404
expect "A creates l1" "$(call "$A" PUT notes/l1 "${W[@]}" -H 'If-None-Match: *' --data '{"text":"hello from A"}')" 201
rev1=$(jq -r .rev "$work/body")
if grep -qi '^cache-control: private, no-store' "$work/h"; then ok "no-store header"; else bad "no-store header"; fi
expect "B feed since=0" "$(call "$B" GET 'notes?since=0' "${R[@]}")" 200
if [ "$(jq -r '.changes[0].id' "$work/body")" = l1 ]; then ok "B sees l1 in the feed"; else bad "B feed: $(cat "$work/body")"; fi
seq=$(jq -r .seq "$work/body")
expect "B reads l1" "$(call "$B" GET notes/l1 "${R[@]}")" 200
if [ "$(jq -r .text "$work/body")" = "hello from A" ]; then ok "B reads A's text"; else bad "B body: $(cat "$work/body")"; fi
expect "A replaces l1" "$(call "$A" PUT notes/l1 "${W[@]}" -H "If-Match: \"$rev1\"" --data '{"text":"edited by A"}')" 200
expect "B stale write: 409" "$(call "$B" PUT notes/l1 "${W[@]}" -H "If-Match: \"$rev1\"" --data '{"text":"stale B"}')" 409
if [ "$(jq -r .current.body.text "$work/body")" = "edited by A" ]; then ok "409 carries A's text"; else bad "409 body: $(cat "$work/body")"; fi
expect "B polls since=$seq" "$(call "$B" GET "notes?since=$seq" "${R[@]}")" 200
if [ "$(jq -r '.changes | length' "$work/body")" = 1 ]; then ok "B's poll has one change"; else bad "B poll: $(cat "$work/body")"; fi
expect "no X-AH-Data: 403" "$(call "$A" GET notes)" 403
expect "sibling Origin write: 403" "$(call "$A" PUT notes/x -H 'X-AH-Data: 1' -H "Origin: $evil" -H 'Content-Type: application/json' -H 'If-None-Match: *' --data '{}')" 403
curl -sS -X OPTIONS -D "$work/h" -o /dev/null -b "$A" -H "Origin: $evil" -H 'Access-Control-Request-Method: PUT' "$origin/__ah/data/notes/x"
if grep -qi '^access-control-allow' "$work/h"; then bad "OPTIONS sent CORS headers"; else ok "OPTIONS has no CORS headers"; fi
expect "bearer status" "$(curl -sS -o "$work/body" -w '%{http_code}' -H "Authorization: Bearer $tok" "$base/v1/sites/$site/data")" 200
if [ "$(jq -r .docs "$work/body")" = 1 ]; then ok "status shows 1 doc"; else bad "status: $(cat "$work/body")"; fi
"$ah" data export "$site" >"$work/export"
if [ "$(wc -l <"$work/export" | tr -d ' ')" = 1 ]; then ok "export has 1 doc"; else bad "export: $(cat "$work/export")"; fi
"$ah" data off "$site" >/dev/null
expect "data off: 404" "$(call "$A" GET notes "${R[@]}")" 404
"$ah" data on "$site" >/dev/null
expect "data on again" "$(call "$A" GET notes/l1 "${R[@]}")" 200
expect "A deletes l1" "$(call "$A" DELETE notes/l1 -H 'X-AH-Data: 1' -H "Origin: $origin" -H "If-Match: $(etag)")" 200

echo "passed=$pass failed=$fail"
[ "$fail" = 0 ]
