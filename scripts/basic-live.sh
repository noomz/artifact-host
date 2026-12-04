#!/bin/sh
# Live check of HTTP Basic auth against a real ah serve and MinIO. It builds ah
# from this checkout, starts MinIO in Docker, publishes an owner-only and a
# public site, then drives every Basic rule with curl -u: reads only, the token
# in the password field, the challenge only over (forwarded) HTTPS, the content
# host route decided before the credential, a stale Basic token read as
# anonymous, and no-store/CORP on credentialed reads. Exits 1 if any check fails.
#
# Usage: scripts/basic-live.sh
# Env: AH_LIVE_MINIO_PORT (default 19320), AH_LIVE_PORT (default 19321).
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
minio_port=${AH_LIVE_MINIO_PORT:-19320}
port=${AH_LIVE_PORT:-19321}
container="ah-basic-minio"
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
	--sqlite "$work/ah.db" --content-domain "$zone" --s3-bucket artifacts \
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
stale=$(openssl rand -hex 32)

failed=0
# req METHOD PATH [curl args...]: prints the status; body and headers land in
# $work/body and $work/head.
req() {
	method=$1 path=$2
	shift 2
	curl -sS -X "$method" -D "$work/head" -o "$work/body" -w '%{http_code}' "$@" "$base$path"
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
realm='Basic realm="artifact-host"'

# Contract 1-2: Basic reads with the token in the password field; the username is free.
check "private page, curl -u" 200 "$(req GET "/s/$priv/" -u "x:$tok")" \
	"Cache-Control=no-store" "Cross-Origin-Resource-Policy=same-origin"
grep -q basic-live "$work/body" || { echo "FAIL private page body" >&2; failed=1; }
check "private page, empty username" 200 "$(req GET "/s/$priv/" -u ":$tok")"
check "private page, HEAD -u" 200 "$(curl -sS -I -D "$work/head" -o "$work/body" -w '%{http_code}' -u "x:$tok" "$base/s/$priv/")"
check "private page, admin token -u" 200 "$(req GET "/s/$priv/" -u "admin:$admin")"
check "private page, bearer" 200 "$(req GET "/s/$priv/" -H "Authorization: Bearer $tok")" "Cache-Control=no-store"
check "api read, curl -u" 200 "$(req GET /v1/sites -u "x:$tok")"
grep -q "$priv" "$work/body" || { echo "FAIL /v1/sites body lacks $priv" >&2; failed=1; }
check "admin api read, curl -u" 200 "$(req GET /v1/quota -u "x:$admin")"

# Contract 3: challenge only over HTTPS, only on /v1 and /s/ reads.
check "anon private, plaintext: no challenge" 401 "$(req GET "/s/$priv/")" "WWW-Authenticate="
check "anon private, https: challenge" 401 "$(req GET "/s/$priv/" -H "$https")" "WWW-Authenticate=$realm"
check "anon api, https: challenge" 401 "$(req GET /v1/sites -H "$https")" "WWW-Authenticate=$realm"
check "wrong token -u, https: challenge" 401 "$(req GET "/s/$priv/" -u "x:$stale" -H "$https")" "WWW-Authenticate=$realm"
check "/admin with -u admin: login page" 303 "$(req GET /admin -u "x:$admin" -H "$https")" "Location=/admin/login" "WWW-Authenticate="
check "/admin/thumbs with -u admin: refused" 401 "$(req GET "/admin/thumbs/$priv" -u "x:$admin" -H "$https")" "WWW-Authenticate="
check "/admin with bearer admin" 200 "$(req GET /admin -H "Authorization: Bearer $admin")"
check "/admin/thumbs anon, https: no challenge" 401 "$(req GET "/admin/thumbs/$priv" -H "$https")" "WWW-Authenticate="

# Contract 1: Basic never writes, even with the admin token.
check "POST /v1/users with -u admin" 401 "$(req POST /v1/users -u "x:$admin" -H "$https" -H 'Content-Type: application/json' -d '{"name":"eve"}')" "WWW-Authenticate="
check "PATCH site with -u" 401 "$(req PATCH "/v1/sites/$priv" -u "x:$tok" -H 'Content-Type: application/json' -d '{"visibility":"public"}')"
check "DELETE site with -u" 401 "$(req DELETE "/v1/sites/$priv" -u "x:$tok")"
check "site survives the -u DELETE" 200 "$(req GET "/s/$priv/" -u "x:$tok")"

# Contract 4-5: Basic is not a bearer for routing; a stale Basic token is anonymous.
loc="http://$pub.$zone:$port/"
check "public, anonymous: content host" 302 "$(req GET "/s/$pub/")" "Location=$loc"
check "public, live -u: content host" 302 "$(req GET "/s/$pub/" -u "x:$tok")" "Location=$loc"
check "public, stale -u: content host" 302 "$(req GET "/s/$pub/" -u "x:$stale" -H "$https")" "Location=$loc" "WWW-Authenticate="
check "public, bearer: stays on admin host" 200 "$(req GET "/s/$pub/" -H "Authorization: Bearer $tok")"
# With a content domain every anonymous-readable page leaves the admin host
# before the credential is read, so here a stale Basic token can only be shown to
# get what an anonymous caller gets. The degrade itself (stale Basic on a public
# page, no content domain) is covered by TestStaleBasicReadsAsAnonymous in internal/httpapi.
anon=$(req GET "/s/$priv/")
check "private page, stale -u: same as anonymous" "$anon" "$(req GET "/s/$priv/" -u "x:$stale")"
check "api read, stale bearer: a failure" 401 "$(req GET /v1/projects -H "Authorization: Bearer $stale")"

# Contract 6: an anonymous public read keeps caching and embeddability.
check "public on content host, anonymous" 200 "$(req GET / -H "Host: $pub.$zone:$port")" \
	"Cross-Origin-Resource-Policy="

if [ "$failed" -ne 0 ]; then
	echo "basic_live_FAILED" >&2
	exit 1
fi
echo basic_live_ok
