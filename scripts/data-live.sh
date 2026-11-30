#!/bin/sh
# Live check of site data routes (docs/site-data/SPEC.md I.data, V1-V10)
# against a real ah serve and MinIO. It builds ah from this checkout, starts
# MinIO in Docker, publishes a password-protected site, turns data on, logs
# in twice with curl, and runs every route and error code. Exits 1 on the
# first status or body that differs.
#
# Usage: scripts/data-live.sh
# Env: AH_LIVE_MINIO_PORT (default 19310), AH_LIVE_PORT (default 19311).
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
minio_port=${AH_LIVE_MINIO_PORT:-19310}
port=${AH_LIVE_PORT:-19311}
container="ah-d3-minio"
zone="u.ah-live.test"
work=$(mktemp -d)
server_pid=
stop_server() {
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
		server_pid=
	fi
}
cleanup() {
	stop_server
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
start_server() {
	"$ah" serve --listen "127.0.0.1:$port" --base-url "$ARTIFACT_HOST_URL" --sqlite "$work/ah.db" \
		--content-domain "$zone" --s3-bucket artifacts --s3-endpoint "http://127.0.0.1:$minio_port" >>"$work/serve.log" 2>&1 &
	server_pid=$!
	i=0
	until curl -sf "$ARTIFACT_HOST_URL/healthz" >/dev/null; do
		i=$((i + 1))
		[ "$i" -lt 60 ] || { cat "$work/serve.log" >&2; exit 1; }
		sleep 0.25
	done
}
start_server

ada=$("$ah" user add ada)
ada_tok=$(printf '%s' "$ada" | jq -er .token)
ada_id=$(printf '%s' "$ada" | jq -er .id)
mkdir -p "$work/site"
printf '<h1>transcript</h1>' >"$work/site/index.html"
publish() { ARTIFACT_HOST_TOKEN=$ada_tok "$ah" publish --name "$1" --visibility owner "$work/site" | jq -er .id; }
site=$(publish Transcript)
sibling=$(publish Sibling)
for s in "$site" "$sibling"; do
	printf 'live-data-password' | ARTIFACT_HOST_TOKEN=$ada_tok "$ah" password set "$s" --stdin >/dev/null
done
sql() { sqlite3 -cmd '.timeout 5000' "$@"; }

host="$site.$zone:$port"
sib_host="$sibling.$zone:$port"
origin="http://$host"
resolve="--resolve $site.$zone:$port:127.0.0.1 --resolve $sibling.$zone:$port:127.0.0.1"

# login JAR HOST: a password session through the real login form.
login() {
	# shellcheck disable=SC2086
	page=$(curl -sS $resolve -c "$1" "http://$2/__ah/login?next=/")
	csrf=$(printf '%s' "$page" | sed -n 's/.*name="csrf" value="\([^"]*\)".*/\1/p')
	# shellcheck disable=SC2086
	code=$(curl -sS $resolve -b "$1" -c "$1" -o /dev/null -w '%{http_code}' -H "Origin: http://$2" \
		--data-urlencode "csrf=$csrf" --data-urlencode "next=/" --data-urlencode "password=live-data-password" "http://$2/__ah/login")
	[ "$code" = 303 ] || { echo "login on $2: HTTP $code" >&2; exit 1; }
}
login "$work/alice" "$host"
login "$work/bob" "$host"
login "$work/carol" "$host"
login "$work/sib" "$sib_host"

failed=0
# call JAR METHOD PATH [curl args...]: prints the status, keeps body and
# headers in $work/body and $work/head. XAH, ORG and CT replace the
# X-AH-Data, Origin and Content-Type a page sends; set empty, the header is
# left out. Set them inside the $(...) so they end with it.
call() {
	jar=$1 method=$2 path=$3
	shift 3
	xah=${XAH-1} org=${ORG-$origin} ct=${CT-application/json}
	if [ -n "$xah" ]; then set -- -H "X-AH-Data: $xah" "$@"; fi
	if [ "$method" != GET ]; then
		if [ -n "$org" ]; then set -- -H "Origin: $org" "$@"; fi
		if [ -n "$ct" ]; then set -- -H "Content-Type: $ct" "$@"; fi
	fi
	if [ -n "$jar" ]; then set -- -b "$jar" "$@"; fi
	# shellcheck disable=SC2086
	curl -sS $resolve -X "$method" -D "$work/head" -o "$work/body" -w '%{http_code}' "$@" "http://$host/__ah/data/$path"
}
# want LABEL WANT_CODE GOT_CODE [JQ_TEST]: checks the code, the V10 headers,
# no CORS header, and optionally the body.
want() {
	ok=ok
	if [ "$3" != "$2" ]; then
		echo "FAIL $1: HTTP $3, want $2: $(head -c 300 "$work/body")" >&2
		ok=FAIL
	fi
	h=$(tr -d '\r' <"$work/head")
	for line in "Cache-Control: private, no-store" "X-Content-Type-Options: nosniff" "Content-Type: application/json"; do
		printf '%s\n' "$h" | grep -qix "$line" || { echo "FAIL $1: missing header $line" >&2; ok=FAIL; }
	done
	if printf '%s\n' "$h" | grep -qi '^access-control-'; then echo "FAIL $1: CORS header sent" >&2; ok=FAIL; fi
	if [ $# -ge 4 ] && ! jq -e "$4" "$work/body" >/dev/null 2>&1; then
		echo "FAIL $1: body $(head -c 300 "$work/body") fails $4" >&2
		ok=FAIL
	fi
	if [ "$ok" = ok ]; then echo "ok   $1"; else failed=1; fi
}
A="$work/alice" B="$work/bob" C="$work/carol"

# V1: data off answers 404 like a missing doc.
want "data off: list 404" 404 "$(call "$A" GET notes)" '.error == "not_found"'
sql "$work/ah.db" "UPDATE sites SET data = 1 WHERE id IN ('$site', '$sibling')"
want "list, empty" 200 "$(call "$A" GET notes)" '.items == [] and .next_cursor == null'
want "feed, empty" 200 "$(call "$A" GET 'notes?since=0')" '.changes == [] and .seq == 0'
want "missing doc 404" 404 "$(call "$A" GET notes/a)" '.error == "not_found"'
cp "$work/body" "$work/notfound"

want "PUT create 201" 201 "$(call "$A" PUT notes/a -H 'If-None-Match: *' --data '{"who":"alice","text":"hello"}')" '.id == "a" and .seq == 1'
rev1=$(jq -r .rev "$work/body")
want "GET doc 200" 200 "$(call "$B" GET notes/a)" '.text == "hello"'
grep -qi "^etag: \"$rev1\"" "$work/head" || { echo "FAIL ETag" >&2; failed=1; }
want "PUT replace 200" 200 "$(call "$B" PUT notes/a -H "If-Match: \"$rev1\"" --data '{"who":"alice","text":"hello!"}')" '.seq == 2'
rev2=$(jq -r .rev "$work/body")
want "stale replace 409 with current" 409 "$(call "$A" PUT notes/a -H "If-Match: \"$rev1\"" --data '{}')" ".error == \"conflict\" and .current.rev == \"$rev2\" and .current.body.text == \"hello!\""
want "create over existing 409" 409 "$(call "$A" PUT notes/a -H 'If-None-Match: *' --data '{}')" '.error == "conflict"'
want "POST create 201" 201 "$(call "$A" POST notes --data '[1,2,3]')" '(.id | length) == 32'
want "list 2" 200 "$(call "$A" GET notes)" '(.items | length) == 2'
want "B polls A's edits" 200 "$(call "$B" GET 'notes?since=1')" '(.changes | length) == 2 and .seq == 3'
want "stale delete 409" 409 "$(call "$A" DELETE notes/a -H "If-Match: \"$rev1\"")" '.error == "conflict"'
want "DELETE 200" 200 "$(call "$A" DELETE notes/a -H "If-Match: \"$rev2\"")" '.seq == 4'
rev3=$(jq -r .rev "$work/body")
want "deleted doc 404" 404 "$(call "$A" GET notes/a)"
cmp -s "$work/body" "$work/notfound" || { echo "FAIL deleted doc body differs from missing doc" >&2; failed=1; }
want "replace deleted 404" 404 "$(call "$A" PUT notes/a -H "If-Match: \"$rev3\"" --data '{}')"
want "feed shows tombstone" 200 "$(call "$B" GET 'notes?since=3')" '.changes[0].deleted == true and .changes[0].id == "a"'

# Malformed requests.
want "no precondition 428" 428 "$(call "$A" PUT notes/x --data '{}')" '.error == "precondition_required"'
want "text body 415" 415 "$(CT=text/plain; call "$A" PUT notes/x -H 'If-None-Match: *' --data '{}')"
want "bad JSON 400" 400 "$(call "$A" PUT notes/x -H 'If-None-Match: *' --data '{"open":')" '.error == "invalid"'
want "bad collection 400" 400 "$(call "$A" GET 'Bad')"
head -c $((1024 * 1024 - 2)) /dev/zero | tr '\0' x | sed 's/.*/"&"/' | tr -d '\n' >"$work/max.json"
want "exactly 1 MiB 201" 201 "$(call "$C" PUT notes/max -H 'If-None-Match: *' --data-binary "@$work/max.json")"
printf ' ' >>"$work/max.json"
want "1 MiB + 1 413 too_large" 413 "$(call "$C" PUT notes/over -H 'If-None-Match: *' --data-binary "@$work/max.json")" '.error == "too_large"'

# V2, V3: no session, sibling session, bearer, CSRF.
want "no session 404" 404 "$(call "" GET notes)"
cmp -s "$work/body" "$work/notfound" || { echo "FAIL no-session body differs" >&2; failed=1; }
want "sibling's session 404" 404 "$(call "$work/sib" GET notes)"
want "owner bearer, no session 404" 404 "$(call "" GET notes -H "Authorization: Bearer $ada_tok")"
want "no X-AH-Data 403" 403 "$(XAH=; call "$A" GET notes)" '.error == "forbidden"'
want "wrong Origin 403" 403 "$(ORG=https://evil.example; call "$A" PUT notes/c -H 'If-None-Match: *' --data '{}')"
want "sibling Origin 403" 403 "$(ORG=http://$sib_host; call "$A" PUT notes/c -H 'If-None-Match: *' --data '{}')"
want "no Origin 403" 403 "$(ORG=; call "$A" POST notes --data '{}')"
want "X-AH-Data 0 on a write 403" 403 "$(XAH=0; call "$A" DELETE notes/max -H 'If-Match: "x"')"
# shellcheck disable=SC2086
code=$(curl -sS $resolve -X OPTIONS -D "$work/head" -o "$work/body" -w '%{http_code}' -b "$A" -H "Origin: http://$sib_host" \
	-H 'Access-Control-Request-Method: PUT' -H 'Access-Control-Request-Headers: x-ah-data, content-type' "http://$host/__ah/data/notes/c")
want "preflight 403, no CORS" 403 "$code"
want "nothing written by refused writes" 404 "$(call "$A" GET notes/c)"

# V8: the 31st read in a burst is 429.
i=0
code=200
while [ "$i" -lt 40 ] && [ "$code" = 200 ]; do code=$(call "$B" GET notes); i=$((i + 1)); done
want "read burst 429 after $((i - 1))" 429 "$code" '.error == "rate_limited"'
grep -qi '^retry-after: [1-9]' "$work/head" || { echo "FAIL Retry-After missing" >&2; failed=1; }

# V6: the 65th collection is 413 data_limit. Writes wait out 429s.
put_retry() { # put_retry JAR PATH BODY
	while :; do
		code=$(call "$1" PUT "$2" -H 'If-None-Match: *' --data "$3")
		[ "$code" = 429 ] || break
		sleep "$(tr -d '\r' <"$work/head" | sed -n 's/^[Rr]etry-[Aa]fter: //p')"
	done
	printf '%s' "$code"
}
n=2
while [ "$n" -le 64 ]; do
	code=$(put_retry "$C" "c$n/a" '{}')
	[ "$code" = 201 ] || { echo "FAIL collection $n: HTTP $code $(cat "$work/body")" >&2; failed=1; break; }
	n=$((n + 1))
done
want "collection 65 413 data_limit" 413 "$(put_retry "$C" c65/a '{}')" '.error == "data_limit"'

# V7: quota. Usage counts the 1 MiB doc; a limit 10 bytes above usage
# admits a 10-byte doc and refuses the next.
usage=$(curl -sSf -H "Authorization: Bearer $ada_tok" "$ARTIFACT_HOST_URL/v1/quota" | jq -er '.[0].usage')
curl -sSf -X PUT -H "Authorization: Bearer $ARTIFACT_HOST_ADMIN_TOKEN" -H 'Content-Type: application/json' \
	-d "{\"bytes\": $((usage + 10))}" "$ARTIFACT_HOST_URL/v1/quotas/user/$ada_id" >/dev/null
want "write to the limit 201" 201 "$(put_retry "$A" notes/fits '"12345678"')"
want "past quota 413 quota_exceeded" 413 "$(put_retry "$A" notes/past '1')" ".error == \"quota_exceeded\" and .limit == $((usage + 10))"
curl -sSf -X PUT -H "Authorization: Bearer $ARTIFACT_HOST_ADMIN_TOKEN" -H 'Content-Type: application/json' \
	-d '{"bytes": null}' "$ARTIFACT_HOST_URL/v1/quotas/user/$ada_id" >/dev/null

# V5: age the tombstone past 30 days; the reconciler's first pass on start
# purges it, and a feed from before it is 410 resync.
stop_server
sql "$work/site-data.db" "UPDATE data_docs SET updated_at = updated_at - 31 * 86400 WHERE deleted = 1"
start_server
i=0
until [ "$(sql "$work/site-data.db" "SELECT count(*) FROM data_docs WHERE deleted = 1")" = 0 ]; do
	i=$((i + 1))
	[ "$i" -lt 40 ] || { echo "FAIL tombstone not purged" >&2; failed=1; break; }
	sleep 0.25
done
login "$work/alice" "$host"
want "feed before purge 410 resync" 410 "$(call "$A" GET 'notes?since=1')" '.error == "resync"'
want "feed from 0 after purge" 200 "$(call "$A" GET 'notes?since=0')"

# V1: public cuts data on the next request; data is kept.
printf '' | ARTIFACT_HOST_TOKEN=$ada_tok "$ah" password clear "$site" >/dev/null 2>&1 ||
	curl -sSf -X DELETE -H "Authorization: Bearer $ada_tok" "$ARTIFACT_HOST_URL/v1/sites/$site/password" >/dev/null
curl -sSf -X PATCH -H "Authorization: Bearer $ada_tok" -H 'Content-Type: application/json' -d '{"visibility":"public"}' \
	"$ARTIFACT_HOST_URL/v1/sites/$site" >/dev/null
want "public site 404" 404 "$(call "$A" GET notes)"
want "public site, no session 404" 404 "$(call "" GET notes)"
kept=$(sql "$work/site-data.db" "SELECT count(*) FROM data_docs WHERE site_id = '$site' AND deleted = 0")
[ "$kept" -gt 0 ] || { echo "FAIL data not kept after public" >&2; failed=1; }
echo "ok   data kept after public: $kept docs"

if [ "$failed" != 0 ]; then
	echo "data-live: FAIL" >&2
	exit 1
fi
echo "data-live: ok"
