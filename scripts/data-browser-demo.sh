#!/bin/sh
# Real-browser proof of site data (docs/site-data/SPEC.md V13): start ah and
# MinIO, publish docs/site-data/demo as an owner site with a password and
# --data on, then drive two Chromium contexts with
# scripts/data-browser-demo.py. Shows a line crossing tabs within one poll,
# a same-line edit answered 409 and resolved, data off giving a clean
# error, and a clear answered 410 and reloaded. Screenshots go to OUT_DIR. Exits 1 if a check fails.
#
# Usage: scripts/data-browser-demo.sh OUT_DIR
# Needs: docker, aws, jq, go, python3 with playwright and its Chromium.
# Env: AH_LIVE_MINIO_PORT (default 19610), AH_LIVE_PORT (default 19611).
set -eu
[ $# -eq 1 ] || { echo "usage: $0 OUT_DIR" >&2; exit 2; }
mkdir -p "$1"
out=$(cd "$1" && pwd)
root=$(cd "$(dirname "$0")/.." && pwd)
python3 -c 'import playwright' 2>/dev/null || { echo "python3 cannot import playwright" >&2; exit 2; }
minio_port=${AH_LIVE_MINIO_PORT:-19610}
port=${AH_LIVE_PORT:-19611}
container="ah-d6-minio"
# Chromium resolves every *.localhost name to 127.0.0.1 and treats it as a
# secure context, so the page runs as it would on HTTPS.
zone="u.localhost"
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
export AH_BIN="$work/ah"
export ARTIFACT_HOST_URL="http://127.0.0.1:$port"
ARTIFACT_HOST_ADMIN_TOKEN=$(openssl rand -hex 32)
export ARTIFACT_HOST_ADMIN_TOKEN
"$AH_BIN" serve --listen "127.0.0.1:$port" --base-url "$ARTIFACT_HOST_URL" --sqlite "$work/ah.db" \
	--content-domain "$zone" --s3-bucket artifacts --s3-endpoint "http://127.0.0.1:$minio_port" >>"$work/serve.log" 2>&1 &
server_pid=$!
i=0
until curl -sf "$ARTIFACT_HOST_URL/healthz" >/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 60 ] || { cat "$work/serve.log" >&2; exit 1; }
	sleep 0.25
done

ARTIFACT_HOST_TOKEN=$("$AH_BIN" user add ada | jq -er .token)
export ARTIFACT_HOST_TOKEN
site=$("$AH_BIN" publish --name "Shared transcript" --visibility owner --data on --no-thumbnail "$root/docs/site-data/demo" | jq -er .id)
AH_DEMO_PASSWORD=$(openssl rand -hex 12)
export AH_DEMO_PASSWORD
printf '%s' "$AH_DEMO_PASSWORD" | "$AH_BIN" password set "$site" --stdin >/dev/null

python3 "$root/scripts/data-browser-demo.py" "http://$site.$zone:$port/" "$site" "$out"
echo "all checks passed"
