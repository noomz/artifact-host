#!/bin/sh
# Live check of the site data owner API and CLI (docs/site-data/SPEC.md
# I.dataowner, I.cli) against a real ah serve and MinIO: publish with
# --data on, a page writes through its content host over a password
# session, then ah data status, export, and clear, with the owner's quota
# usage read before and after. Exits 1 on the first check that fails.
#
# Usage: scripts/data-owner-live.sh
# Env: AH_LIVE_MINIO_PORT (default 19410), AH_LIVE_PORT (default 19411).
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
minio_port=${AH_LIVE_MINIO_PORT:-19410}
port=${AH_LIVE_PORT:-19411}
container="ah-d4-minio"
zone="u.ah-live.test"
work=$(mktemp -d)
server_pid=
cleanup() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
	fi
	docker rm -f "$container" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

docker rm -f "$container" >/dev/null 2>&1 || true
docker run -d --name "$container" -p "127.0.0.1:$minio_port:9000" \
	-e MINIO_ROOT_USER=minio -e MINIO_ROOT_PASSWORD=miniopass \
	cgr.dev/chainguard/minio server /data >/dev/null
export AWS_ACCESS_KEY_ID=minio AWS_SECRET_ACCESS_KEY=miniopass AWS_REGION=us-east-1
i=0
until aws --endpoint-url "http://127.0.0.1:$minio_port" s3 ls >/dev/null 2>&1; do
	i=$((i + 1))
	[ "$i" -lt 60 ] || { echo "minio did not start" >&2; exit 1; }
	sleep 0.5
done
aws --endpoint-url "http://127.0.0.1:$minio_port" s3 mb s3://artifacts >/dev/null 2>&1 || true

(cd "$root" && go build -o "$work/ah" ./cmd/ah)
ah="$work/ah"
export ARTIFACT_HOST_URL="http://127.0.0.1:$port"
ARTIFACT_HOST_ADMIN_TOKEN=$(openssl rand -hex 32)
export ARTIFACT_HOST_ADMIN_TOKEN
"$ah" serve --listen "127.0.0.1:$port" --base-url "$ARTIFACT_HOST_URL" --sqlite "$work/ah.db" \
	--content-domain "$zone" --s3-bucket artifacts --s3-endpoint "http://127.0.0.1:$minio_port" >>"$work/serve.log" 2>&1 &
server_pid=$!
i=0
until curl -sf "$ARTIFACT_HOST_URL/healthz" >/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 60 ] || { cat "$work/serve.log" >&2; exit 1; }
	sleep 0.25
done

failed=0
check() {
	if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got $2, want $3" >&2; failed=1; fi
}

ada=$("$ah" user add ada)
ARTIFACT_HOST_TOKEN=$(printf '%s' "$ada" | jq -er .token)
export ARTIFACT_HOST_TOKEN
mkdir -p "$work/site"
printf '<h1>transcript</h1>' >"$work/site/index.html"
site=$("$ah" publish --name Transcript --visibility owner --data on "$work/site" | jq -er .id)
printf 'live-data-password' | "$ah" password set "$site" --stdin >/dev/null
check "publish --data on: status" "$("$ah" data status "$site" | jq -c '[.data, .docs, .bytes]')" '["on",0,0]'
usage() { "$ah" quota | jq -er '.[] | select(.owner_type == "user") | .usage'; }
before=$(usage)

host="$site.$zone:$port"
resolve="--resolve $site.$zone:$port:127.0.0.1"
jar="$work/jar"
# shellcheck disable=SC2086
page=$(curl -sS $resolve -c "$jar" "http://$host/__ah/login?next=/")
csrf=$(printf '%s' "$page" | sed -n 's/.*name="csrf" value="\([^"]*\)".*/\1/p')
# shellcheck disable=SC2086
code=$(curl -sS $resolve -b "$jar" -c "$jar" -o /dev/null -w '%{http_code}' -H "Origin: http://$host" \
	--data-urlencode "csrf=$csrf" --data-urlencode "next=/" --data-urlencode "password=live-data-password" "http://$host/__ah/login")
check "password login" "$code" 303
doc='{"speaker":"ann","text":"hello from the page"}'
page_call() {
	# shellcheck disable=SC2086
	curl -sS $resolve -b "$jar" -H "X-AH-Data: 1" -H "Origin: http://$host" -o "$work/body" -w '%{http_code}' "$@"
}
check "page writes a doc" "$(page_call -X PUT -H 'Content-Type: application/json' -H 'If-None-Match: *' --data "$doc" "http://$host/__ah/data/lines/l1")" 201
check "page reads the feed" "$(page_call "http://$host/__ah/data/lines?since=0")" 200
seq=$(jq -er .seq "$work/body")

check "bearer writes a doc on /v1" "$(curl -sS -o /dev/null -w '%{http_code}' -X PUT -H "Authorization: Bearer $ARTIFACT_HOST_TOKEN" \
	-H 'Content-Type: application/json' -H 'If-None-Match: *' --data '{"note":"from a script"}' \
	"$ARTIFACT_HOST_URL/v1/sites/$site/data/notes/n1")" 201
"$ah" data export "$site" >"$work/export.ndjson"
check "export lines" "$(wc -l <"$work/export.ndjson" | tr -d ' ')" 2
check "export has the page's doc" "$(jq -c 'select(.collection == "lines") | .body' "$work/export.ndjson")" "$(printf '%s' "$doc" | jq -c .)"
check "export --collection" "$("$ah" data export "$site" --collection notes | jq -r .id)" n1
status=$("$ah" data status "$site")
bytes=$(printf '%s' "$status" | jq -er .bytes)
check "status counts both docs" "$(printf '%s' "$status" | jq -c '[.docs, [.collections[].name]]')" '[2,["lines","notes"]]'
during=$(usage)
check "quota usage includes data" "$((during - before))" "$bytes"

check "clear prints empty status" "$("$ah" data clear "$site" | jq -c '[.docs, .bytes]')" '[0,0]'
check "quota freed at once" "$(usage)" "$before"
check "page poll from old seq resyncs" "$(page_call "http://$host/__ah/data/lines?since=$seq")" 410
check "page reload sees nothing" "$(page_call "http://$host/__ah/data/lines?since=0" && jq -c '.changes' "$work/body")" '200[]'
"$ah" data off "$site"
check "data off: page gets 404" "$(page_call "http://$host/__ah/data/lines")" 404
check "data off: owner status still answers" "$("$ah" data status "$site" | jq -r .data)" off

[ "$failed" = 0 ] || exit 1
echo "all checks passed"
