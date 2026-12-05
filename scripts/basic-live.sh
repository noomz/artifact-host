#!/bin/sh
# Live check of HTTP Basic auth against a real ah serve and MinIO. It builds ah
# from this checkout, starts MinIO in Docker, publishes an owner-only, a granted
# and a public site, then drives every Basic rule with curl -u: the token in the
# password field reads like a bearer token, never writes, never opens /admin,
# and the server never sends a Basic challenge. On the content host, the
# site's password or a share link token as the Basic password reads that site.
# Exits 1 if any check fails.
#
# Usage: scripts/basic-live.sh
# Env: AH_LIVE_MINIO_PORT (default 19320), AH_LIVE_PORT (default 19321).
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
minio_port=${AH_LIVE_MINIO_PORT:-19320}
port=${AH_LIVE_PORT:-19321}
container="ah-basic-minio-$$"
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
base="http://127.0.0.1:$port"
export ARTIFACT_HOST_URL="$base"
ARTIFACT_HOST_ADMIN_TOKEN=$(openssl rand -hex 32)
export ARTIFACT_HOST_ADMIN_TOKEN
admin=$ARTIFACT_HOST_ADMIN_TOKEN
# curl connects from 127.0.0.1, so its X-Forwarded-Proto stands in for the TLS proxy.
ARTIFACT_HOST_TRUSTED_PROXIES=127.0.0.1/32 "$ah" serve --listen "127.0.0.1:$port" --base-url "$base" \
	--sqlite "$work/ah.db" --data-sqlite "$work/site-data.db" --content-domain "$zone" --s3-bucket artifacts \
	--s3-endpoint "http://127.0.0.1:$minio_port" >>"$work/serve.log" 2>&1 &
server_pid=$!
i=0
until curl -sf "$base/healthz" >/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 60 ] || { cat "$work/serve.log" >&2; exit 1; }
	sleep 0.25
done

tok=$("$ah" user add ada | jq -er .token)
mkdir -p "$work/site"
printf '<h1>basic-live</h1>' >"$work/site/index.html"
publish() { ARTIFACT_HOST_TOKEN=$tok "$ah" publish --name "$1" --visibility "$2" "$work/site" | jq -er .id; }
priv=$(publish Private owner)
pub=$(publish Public public)
granted=$(publish Granted owner)
printf 'basic-live-password' | ARTIFACT_HOST_TOKEN=$tok "$ah" password set "$granted" --stdin >/dev/null
stale=$(openssl rand -hex 32)

failed=0
# req METHOD PATH [curl args...]: prints the status; body and headers land in
# $work/body and $work/head.
# A curl failure prints curl-exit-N, so a cut-off response cannot pass on its status.
req() {
	method=$1 path=$2
	shift 2
	curl -sS -X "$method" -D "$work/head" -o "$work/body" -w '%{http_code}' "$@" "$base$path" || echo "curl-exit-$?"
}
hdr() { tr -d '\r' <"$work/head" | grep -i "^$1:" | sed 's/^[^:]*: *//' | head -n 1; }
# check LABEL WANT GOT [HEADER=VALUE ...]: VALUE empty means the header is absent.
check() {
	label=$1 want=$2 got=$3
	shift 3
	ok=ok
	if [ "$got" != "$want" ]; then
		echo "FAIL $label: HTTP $got, want $want: $(head -c 200 "$work/body")" >&2
		ok=FAIL
	fi
	for kv in "$@"; do
		name=${kv%%=*} val=${kv#*=}
		have=$(hdr "$name")
		if [ "$have" != "$val" ]; then
			echo "FAIL $label: $name '$have', want '$val'" >&2
			ok=FAIL
		fi
	done
	if [ "$ok" = ok ]; then echo "ok   $label"; else failed=1; fi
}
https="X-Forwarded-Proto: https"

# Basic = the account token, any username, on reads.
check "private page, curl -u" 200 "$(req GET "/s/$priv/" -u "x:$tok")" "WWW-Authenticate=" "Cache-Control=no-store"
grep -q basic-live "$work/body" || { echo "FAIL private page body" >&2; failed=1; }
check "private page, empty username" 200 "$(req GET "/s/$priv/" -u ":$tok")"
check "private page, HEAD -u" 200 "$(req HEAD "/s/$priv/" -I -u "x:$tok")"
check "private page, admin token -u" 200 "$(req GET "/s/$priv/" -u "admin:$admin")"
check "private page, bearer" 200 "$(req GET "/s/$priv/" -H "Authorization: Bearer $tok")"
check "api read, curl -u" 200 "$(req GET /v1/sites -u "x:$tok")"
grep -q "$priv" "$work/body" || { echo "FAIL /v1/sites body lacks $priv" >&2; failed=1; }
check "admin api read, curl -u" 200 "$(req GET /v1/quota -u "x:$admin")"

# Like a bearer token, a valid -u keeps the read on the admin host, so curl -u
# reads a granted or public site without a redirect.
check "granted page, curl -u" 200 "$(req GET "/s/$granted/" -u "x:$tok")"
grep -q basic-live "$work/body" || { echo "FAIL granted page body" >&2; failed=1; }
check "public page, curl -u" 200 "$(req GET "/s/$pub/" -u "x:$tok")"
check "public page, anonymous: content host" 302 "$(req GET "/s/$pub/")" "Location=http://$pub.$zone:$port/"
check "granted page, anonymous: content host" 302 "$(req GET "/s/$granted/")" "Location=http://$granted.$zone:$port/"

# No challenge, ever: a browser is never asked for the token and never caches it.
check "wrong token -u: 401" 401 "$(req GET "/s/$priv/" -u "x:$stale" -H "$https")" "WWW-Authenticate="
check "anon private, https: no challenge" 401 "$(req GET "/s/$priv/" -H "$https")" "WWW-Authenticate="
check "anon api, https: no challenge" 401 "$(req GET /v1/sites -H "$https")" "WWW-Authenticate="

# /admin takes the session or a bearer admin token, never Basic.
check "/admin with -u admin: login page" 303 "$(req GET /admin -u "x:$admin" -H "$https")" "Location=/admin/login"
check "/admin/thumbs with -u admin: refused" 401 "$(req GET "/admin/thumbs/$priv" -u "x:$admin" -H "$https")"
check "/admin with bearer admin" 200 "$(req GET /admin -H "Authorization: Bearer $admin")"

# Basic never writes, even with the admin token.
check "POST /v1/users with -u admin" 401 "$(req POST /v1/users -u "x:$admin" -H 'Content-Type: application/json' -d '{"name":"eve"}')"
check "PATCH site with -u" 401 "$(req PATCH "/v1/sites/$priv" -u "x:$tok" -H 'Content-Type: application/json' -d '{"visibility":"public"}')"
check "DELETE site with -u" 401 "$(req DELETE "/v1/sites/$priv" -u "x:$tok")"
check "site survives the -u DELETE" 200 "$(req GET "/s/$priv/" -u "x:$tok")"

# Content host: the site's own password or a live share link token as the
# Basic password reads that site; nothing else does.
ch="http://$granted.$zone:$port"
res="--resolve $granted.$zone:$port:127.0.0.1"
creq() {
	path=$1
	shift
	# shellcheck disable=SC2086
	curl -sS --noproxy '*' $res -D "$work/head" -o "$work/body" -w '%{http_code}' "$@" "$ch$path" || echo "curl-exit-$?"
}
check "content host, no Basic: password form" 303 "$(creq /)" "Location=/__ah/login?next=%2F"
check "content host, site password -u" 200 "$(creq / -u "agent:basic-live-password")" "WWW-Authenticate="
grep -q basic-live "$work/body" || { echo "FAIL content host body" >&2; failed=1; }
check "content host, site password again (cached)" 200 "$(creq / -u "agent:basic-live-password")"
check "content host, wrong password -u: 401" 401 "$(creq / -u "agent:not-the-password")" "WWW-Authenticate="
check "content host, account token -u" 200 "$(creq / -u "x:$tok")"
link_tok=$(ARTIFACT_HOST_TOKEN=$tok "$ah" link create "$granted" | jq -er .url | sed 's#.*/##')
check "content host, link token -u" 200 "$(creq / -u "x:$link_tok")"
printf 'basic-live-new-password' | ARTIFACT_HOST_TOKEN=$tok "$ah" password set "$granted" --stdin >/dev/null
check "content host, old password after change: 401" 401 "$(creq / -u "agent:basic-live-password")"
check "content host, new password" 200 "$(creq / -u "agent:basic-live-new-password")"
# The documented way: a chmod 600 curl config file, quoted, so spaces work.
printf 'basic live spaced password' | ARTIFACT_HOST_TOKEN=$tok "$ah" password set "$granted" --stdin >/dev/null
printf 'user = "x:basic live spaced password"\n' >"$work/curlrc"
chmod 600 "$work/curlrc"
check "content host, spaced password via curl -K (as documented)" 200 "$(creq / -K "$work/curlrc")"
# Last, since it leaves this IP limited: 5 wrong tries, then 429.
for i in 1 2 3 4 5; do creq / -u "agent:wrong-$i" >/dev/null; done
check "content host, 6th wrong try: 429" 429 "$(creq / -u "agent:wrong-6")"

if [ "$failed" -ne 0 ]; then
	echo "basic_live_FAILED" >&2
	exit 1
fi
echo basic_live_ok
