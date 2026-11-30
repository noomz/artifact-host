#!/usr/bin/env bash
# Live check of P7 thumbnails (V18-V21, PLAN P7 Live and Perf) on the deploy
# topology: deploy/docker-compose.yml plus scripts/thumb-live.compose.yml,
# with MinIO on 127.0.0.1:9107 and ah on 127.0.0.1:18088.
#
# It measures a baseline with no renderer, then checks the sidecar's
# isolation, renders the hostile page, floods the renderer while timing the
# API, stops the renderer during a publish, and revokes access to a thumbnail
# in Chromium. Results go to $OUT (a new temp dir by default). KEEP=1 leaves
# the stack up.
# Needs docker compose, aws, curl, jq, node with playwright.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
out=${OUT:-$(mktemp -d)}
mkdir -p "$out"
export LIVE_ADMIN_TOKEN=${LIVE_ADMIN_TOKEN:-$(openssl rand -hex 24)}
compose=(docker compose -p ah-thumb-live -f "$root/deploy/docker-compose.yml" -f "$here/thumb-live.compose.yml")
api=http://127.0.0.1:18088
log() { echo "== $*" | tee -a "$out/summary.txt"; }
[[ ${KEEP:-} == 1 ]] || trap '"${compose[@]}" down -v >/dev/null 2>&1' EXIT

up() {
	LIVE_RENDERER_URL=$1 "${compose[@]}" up -d --build --quiet-pull >/dev/null 2>&1
	for _ in $(seq 60); do curl -sf "$api/healthz" >/dev/null && return; sleep 1; done
	echo "ah did not come up" >&2; "${compose[@]}" logs ah >&2; exit 1
}
user() {
	curl -sf -X POST -H "Authorization: Bearer $LIVE_ADMIN_TOKEN" -d "{\"name\":\"$1\"}" "$api/v1/users" | jq -r .token
}
# p50 and p90 in ms of n GETs of /healthz.
healthz_p50() {
	for _ in $(seq "$1"); do curl -s -o /dev/null -w '%{time_total}\n' "$api/healthz"; done |
		sort -n | awk '{ v[NR] = $1 * 1000 } END { printf "n=%d p50=%.2fms p90=%.2fms\n", NR, v[int((NR + 1) / 2)], v[int(NR * 0.9 + 0.5)] }'
}
publish_dir() { # dir token [visibility] -> site id
	COPYFILE_DISABLE=1 tar -C "$1" -cf "$out/site.tar" .
	curl -sf -X POST -H "Authorization: Bearer $2" -H "Visibility: ${3:-public}" --data-binary @"$out/site.tar" "$api/v1/sites" | jq -r .id
}
wait_thumb() { # site token file seconds
	for _ in $(seq "$4"); do
		[[ $(curl -s -o "$3" -w '%{http_code}' -H "Authorization: Bearer $2" "$api/v1/sites/$1/thumbnail") == 200 ]] && return 0
		sleep 1
	done
	return 1
}

log "baseline: same binary, ARTIFACT_HOST_RENDERER_URL empty"
"${compose[@]}" up -d minio >/dev/null 2>&1
for _ in $(seq 30); do AWS_ACCESS_KEY_ID=minio AWS_SECRET_ACCESS_KEY=miniopass aws --endpoint-url http://127.0.0.1:9107 --region us-east-1 s3 mb s3://ah-live >/dev/null 2>&1 && break; sleep 1; done
up ""
ada=$(user ada)
log "healthz $(healthz_p50 200)"
log "publish $(ARTIFACT_HOST_URL=$api ARTIFACT_HOST_TOKEN=$ada "$root/scripts/publish-probe.sh" 20)"

log "renderer on"
# Recreating ah empties its tmpfs DB, so the users are made again.
up http://renderer:9222
ada=$(user ada)
bob=$(user bob)
rid=$("${compose[@]}" ps -q renderer)
docker inspect "$rid" --format 'readonly={{.HostConfig.ReadonlyRootfs}} capdrop={{.HostConfig.CapDrop}} ports={{json .HostConfig.PortBindings}} mounts={{len .Mounts}} memory={{.HostConfig.Memory}} networks={{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' | tee -a "$out/summary.txt"
docker network inspect ah-thumb-live_render --format 'render network internal={{.Internal}}' | tee -a "$out/summary.txt"
probe() { # from inside the sidecar, below Chromium
	if docker exec "$rid" timeout 3 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null; then echo "tcp $1:$2 from sidecar: connected"; else echo "tcp $1:$2 from sidecar: refused"; fi | tee -a "$out/summary.txt"
}
probe 1.1.1.1 443
probe 169.254.169.254 80
probe minio 9000
probe canary 80
probe ah 8080

log "hostile page"
mkdir -p "$out/hostile"
cp "$root/internal/render/testdata/hostile/"* "$out/hostile/"
head -c $((6 << 20)) /dev/zero | tr '\0' b >"$out/hostile/big.bin"
for i in 1 2 3 4 5; do head -c $((9 << 19)) /dev/zero | tr '\0' c >"$out/hostile/chunk$i.bin"; done
hostile=$(publish_dir "$out/hostile" "$ada")
wait_thumb "$hostile" "$ada" "$out/hostile.png" 90 || { log "hostile thumbnail missing"; exit 1; }
"${compose[@]}" logs ah 2>&1 | grep "thumbnail $hostile/" | sed 's/^[^|]*| //' | tee -a "$out/summary.txt"
log "canary hits: $("${compose[@]}" logs canary 2>&1 | grep -c '"GET\|"POST\|HTTP/' || true)"

log "flood: 4 pages of 1000 CDN fetches while timing the API"
floods=()
for _ in 1 2 3 4; do floods+=("$(publish_dir "$root/internal/render/testdata/flood" "$ada")"); done
ahid=$("${compose[@]}" ps -q ah)
( for _ in $(seq 90); do docker stats --no-stream --format '{{.Name}} {{.MemUsage}} cpu={{.CPUPerc}}' "$rid" "$ahid"; done >"$out/flood-stats.txt" ) &
stats=$!
start=$(date -u +%FT%TZ)
log "healthz during flood $(healthz_p50 200)"
log "publish during flood $(ARTIFACT_HOST_URL=$api ARTIFACT_HOST_TOKEN=$ada "$root/scripts/publish-probe.sh" 20)"
log "flood window $start .. $(date -u +%FT%TZ)"
for f in "${floods[@]}"; do wait_thumb "$f" "$ada" "$out/flood-$f.png" 120 || log "flood $f thumbnail missing"; done
kill "$stats" 2>/dev/null || true
"${compose[@]}" logs -t ah 2>&1 | grep "thumbnail " | sed 's/^[^|]*| //' >"$out/render-log.txt"
for f in "${floods[@]}"; do grep "thumbnail $f/" "$out/render-log.txt" | tee -a "$out/summary.txt"; done
log "renderer memory during flood (max): $(grep renderer "$out/flood-stats.txt" | awk '{print $2}' | sort -h | tail -1)"
log "ah cpu during flood (max): $(grep -- '-ah-' "$out/flood-stats.txt" | sed 's/.*cpu=//' | sort -n | tail -1)"

log "renderer stopped"
"${compose[@]}" stop renderer >/dev/null 2>&1
mkdir -p "$out/plain" && echo '<h1 style="font:64px sans-serif">plain</h1>' >"$out/plain/index.html"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $ada" --data-binary @<(COPYFILE_DISABLE=1 tar -C "$out/plain" -cf - .) "$api/v1/sites")
log "publish with renderer stopped: $code"
sleep 3
"${compose[@]}" logs ah 2>&1 | grep -c 'unavailable' | sed 's/^/unavailable log lines: /' | tee -a "$out/summary.txt"
"${compose[@]}" start renderer >/dev/null 2>&1

log "idle sidecar memory"
sleep 20
docker stats --no-stream --format 'docker stats: {{.MemUsage}}' "$rid" | tee -a "$out/summary.txt"
docker exec "$rid" bash -c 'total=0; for f in /proc/[0-9]*/status; do r=$(awk "/^VmRSS/{print \$2}" "$f" 2>/dev/null); total=$((total + ${r:-0})); done; echo "summed VmRSS: $((total / 1024)) MiB"' | tee -a "$out/summary.txt"

log "revocation in Chromium"
shared=$(publish_dir "$out/plain" "$ada")
wait_thumb "$shared" "$bob" "$out/shared.png" 90 || { log "shared thumbnail missing"; exit 1; }
npm_root=$(npm root -g)
NODE_PATH=${NODE_PATH:-$npm_root:$npm_root/@playwright/cli/node_modules} API=$api SITE=$shared BOB=$bob ADA=$ada \
	node "$here/thumb-revoke.cjs" | tee -a "$out/summary.txt"
"${compose[@]}" logs ah 2>&1 | grep "thumbnail $shared/" | sed 's/^[^|]*| /plain page: /' | tee -a "$out/summary.txt"
log "out: $out"
