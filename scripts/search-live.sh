#!/bin/sh
# Live check of permission-aware search (docs/hierarchy/SPEC.md V10, I.search)
# against a real ah serve and MinIO. It builds ah from this checkout, starts
# MinIO in Docker unless it already runs, seeds two users and two teams
# through the API, and compares ah search and GET /v1/search with result
# lists written by hand below. Exits 1 if any list differs.
#
# Usage: scripts/search-live.sh
# Env: AH_LIVE_MINIO_PORT (default 9105), AH_LIVE_PORT (default 18105).
# AH_LIVE_KEEP=1 leaves the server, DB and MinIO running and prints how to
# reach them.
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
minio_port=${AH_LIVE_MINIO_PORT:-9105}
port=${AH_LIVE_PORT:-18105}
container="ah-p5-minio"
work=$(mktemp -d)
started_minio=0
server_pid=
cleanup() {
	if [ "${AH_LIVE_KEEP:-0}" = 1 ]; then
		echo "kept: ARTIFACT_HOST_URL=$ARTIFACT_HOST_URL ARTIFACT_HOST_ADMIN_TOKEN=$ARTIFACT_HOST_ADMIN_TOKEN db=$work/ah.db pid=$server_pid" >&2
		return
	fi
	if [ -n "$server_pid" ]; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
	fi
	if [ "$started_minio" = 1 ]; then docker rm -f "$container" >/dev/null 2>&1 || true; fi
	rm -rf "$work"
}
trap cleanup EXIT

if ! docker ps --format '{{.Names}}' | grep -qx "$container"; then
	docker rm -f "$container" >/dev/null 2>&1 || true
	docker run -d --name "$container" -p "127.0.0.1:$minio_port:9000" \
		-e MINIO_ROOT_USER=minio -e MINIO_ROOT_PASSWORD=miniopass \
		cgr.dev/chainguard/minio server /data >/dev/null
	started_minio=1
fi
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
	--content-domain u.ah-live.test --s3-bucket artifacts --s3-endpoint "http://127.0.0.1:$minio_port" >"$work/serve.log" 2>&1 &
server_pid=$!
i=0
until curl -sf "$ARTIFACT_HOST_URL/healthz" >/dev/null; do
	i=$((i + 1))
	[ "$i" -lt 60 ] || { cat "$work/serve.log" >&2; exit 1; }
	sleep 0.25
done

# Seed. ada is in no team; bob is in team eng only; team ops has no members.
#
#   ada's tree                         visibility         bob finds it?
#   Alpha             project          inherit            no: not his, nothing shares it
#     Alpha home      artifact         public, #launch    no
#     Team card       artifact         team eng           yes: shared at artifact level
#     Shared          folder           team eng, #launch  yes, path without Alpha
#       Shared report artifact         public             yes; data/chart.svg #fig
#       Shared secret artifact         owner              no: narrows below the share
#       Inner         folder           inherit            yes
#         Inner note  artifact         public             yes
#     Hidden          folder           owner              no
#       Hidden page   artifact         team eng           no: owner above it; index.html #fig; password set
#     ToT2            folder           team ops           no: ops is not his team
#       T2 page       artifact         public             no
#   Beta              project          owner              no
#     Open            folder           team eng           no: Beta denies him above it
#       Beta open     artifact         public             no
#   Gamma             project          team eng, #q4      yes
#     Gamma doc       artifact         public             yes
#     Deep            folder           owner              no
#       Gamma private artifact         public             no
#
#   bob's tree (ada finds none of it)
#   BobProj           project          inherit
#     Bob notes       artifact         owner              index.html #fig
#   EngProj           project owned by team eng
#     Eng wiki        artifact         owner (any eng member)

mkdir -p "$work/sites/plain" "$work/sites/home" "$work/sites/report/data"
printf '<h1>page</h1>' >"$work/sites/plain/index.html"
printf '<h1>home</h1>' >"$work/sites/home/index.html"
printf '<h1>about</h1>' >"$work/sites/home/about.html"
printf '<h1>report</h1>' >"$work/sites/report/index.html"
printf '<svg xmlns="http://www.w3.org/2000/svg"/>' >"$work/sites/report/data/chart.svg"

id() { jq -er .id; }
api() { # api TOKEN METHOD PATH JSON
	curl -sSf -X "$2" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' -d "$4" "$ARTIFACT_HOST_URL$3"
}
publish() { # publish TOKEN DIR NAME PROJECT FOLDER VISIBILITY [TEAM]
	set -- "$@" ""
	ARTIFACT_HOST_TOKEN=$1 "$ah" publish --name "$3" --project "$4" ${5:+--folder "$5"} \
		--visibility "$6" ${7:+--team "$7"} "$work/sites/$2" | id
}

ada=$("$ah" user add ada)
bob=$("$ah" user add bob)
ada_tok=$(printf '%s' "$ada" | jq -er .token)
bob_tok=$(printf '%s' "$bob" | jq -er .token)
eng=$("$ah" team add eng | id)
ops=$("$ah" team add ops | id)
"$ah" team add-member "$eng" "$(printf '%s' "$bob" | id)" >/dev/null

alpha=$(ARTIFACT_HOST_TOKEN=$ada_tok "$ah" project create Alpha | id)
beta=$(ARTIFACT_HOST_TOKEN=$ada_tok "$ah" project create Beta --visibility owner | id)
gamma=$(api "$ada_tok" POST /v1/projects "{\"name\":\"Gamma\",\"visibility\":\"team\",\"team_id\":\"$eng\"}" | id)
folder() { # folder PROJECT NAME PARENT VISIBILITY [TEAM]
	set -- "$@" ""
	api "$ada_tok" POST "/v1/projects/$1/folders" \
		"{\"name\":\"$2\"${3:+,\"parent_id\":\"$3\"},\"visibility\":\"$4\"${5:+,\"team_id\":\"$5\"}}" | id
}
shared=$(folder "$alpha" Shared "" team "$eng")
inner=$(folder "$alpha" Inner "$shared" inherit)
hidden=$(folder "$alpha" Hidden "" owner)
tot2=$(folder "$alpha" ToT2 "" team "$ops")
open=$(folder "$beta" Open "" team "$eng")
deep=$(folder "$gamma" Deep "" owner)

home=$(publish "$ada_tok" home "Alpha home" "$alpha" "" public)
publish "$ada_tok" plain "Team card" "$alpha" "" team "$eng" >/dev/null
report=$(publish "$ada_tok" report "Shared report" "$alpha" "$shared" public)
publish "$ada_tok" plain "Shared secret" "$alpha" "$shared" owner >/dev/null
publish "$ada_tok" plain "Inner note" "$alpha" "$inner" public >/dev/null
hpage=$(publish "$ada_tok" plain "Hidden page" "$alpha" "$hidden" team "$eng")
publish "$ada_tok" plain "T2 page" "$alpha" "$tot2" public >/dev/null
publish "$ada_tok" plain "Beta open" "$beta" "$open" public >/dev/null
publish "$ada_tok" plain "Gamma doc" "$gamma" "" public >/dev/null
publish "$ada_tok" plain "Gamma private" "$gamma" "$deep" public >/dev/null

export ARTIFACT_HOST_TOKEN="$ada_tok"
"$ah" tag add "$home" launch >/dev/null
"$ah" tag add "$shared" launch >/dev/null
"$ah" tag add "$gamma" q4 >/dev/null
"$ah" tag add "$report" --path data/chart.svg fig >/dev/null
"$ah" tag add "$hpage" --path index.html fig >/dev/null
printf 'live-check-password' | "$ah" password set "$hpage" --stdin >/dev/null

export ARTIFACT_HOST_TOKEN="$bob_tok"
bobproj=$("$ah" project create BobProj | id)
engproj=$("$ah" project create EngProj --team "$eng" | id)
notes=$(publish "$bob_tok" plain "Bob notes" "$bobproj" "" owner)
publish "$bob_tok" plain "Eng wiki" "$engproj" "" owner >/dev/null
"$ah" tag add "$notes" --path index.html fig >/dev/null
unset ARTIFACT_HOST_TOKEN

# Compare. Each result is one line: kind, path, then its tags. Lists are
# compared sorted, duplicates kept, so an item listed twice fails.
line='"\(.kind) \(.path)" + (if (.tags | length) > 0 then " #" + (.tags | join(" #")) else "" end)'
failed=0
check() { # check LABEL TOKEN QUERY_STRING [AH_SEARCH_ARGS...] <<expected
	label=$1 tok=$2 qs=$3 ok=ok
	shift 3
	LC_ALL=C sort >"$work/want"
	ARTIFACT_HOST_TOKEN=$tok "$ah" search "$@" | jq -r ".[] | $line" | LC_ALL=C sort >"$work/cli"
	curl -sSf -H "Authorization: Bearer $tok" "$ARTIFACT_HOST_URL/v1/search?$qs" >"$work/page"
	jq -r ".items[] | $line" "$work/page" | LC_ALL=C sort >"$work/http"
	if [ "$(jq -r '.next_cursor // ""' "$work/page")" != "" ]; then
		echo "FAIL $label: HTTP result has a second page" >&2
		ok=FAIL
	fi
	for got in cli http; do
		if ! diff -u "$work/want" "$work/$got" >"$work/diff"; then
			echo "FAIL $label ($got): want -, got +" >&2
			cat "$work/diff" >&2
			ok=FAIL
		fi
	done
	if [ "$ok" = ok ]; then echo "ok   $label"; else failed=1; fi
}
status() { # status LABEL TOKEN QUERY_STRING WANT_CODE
	code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $2" "$ARTIFACT_HOST_URL/v1/search?$3")
	if [ "$code" != "$4" ]; then
		echo "FAIL $1: HTTP $code, want $4" >&2
		failed=1
		return
	fi
	echo "ok   $1"
}

check "ada, empty q" "$ada_tok" "" <<'EOF'
project Alpha
artifact Alpha/Alpha home #launch
file Alpha/Alpha home/about.html
file Alpha/Alpha home/index.html
artifact Alpha/Team card
file Alpha/Team card/index.html
folder Alpha/Shared #launch
artifact Alpha/Shared/Shared report
file Alpha/Shared/Shared report/index.html
file Alpha/Shared/Shared report/data/chart.svg #fig
artifact Alpha/Shared/Shared secret
file Alpha/Shared/Shared secret/index.html
folder Alpha/Shared/Inner
artifact Alpha/Shared/Inner/Inner note
file Alpha/Shared/Inner/Inner note/index.html
folder Alpha/Hidden
artifact Alpha/Hidden/Hidden page
file Alpha/Hidden/Hidden page/index.html #fig
folder Alpha/ToT2
artifact Alpha/ToT2/T2 page
file Alpha/ToT2/T2 page/index.html
project Beta
folder Beta/Open
artifact Beta/Open/Beta open
file Beta/Open/Beta open/index.html
project Gamma #q4
artifact Gamma/Gamma doc
file Gamma/Gamma doc/index.html
folder Gamma/Deep
artifact Gamma/Deep/Gamma private
file Gamma/Deep/Gamma private/index.html
EOF

check "bob, empty q" "$bob_tok" "" <<'EOF'
project BobProj
artifact BobProj/Bob notes
file BobProj/Bob notes/index.html #fig
project EngProj
artifact EngProj/Eng wiki
file EngProj/Eng wiki/index.html
artifact Team card
file Team card/index.html
folder Shared #launch
artifact Shared/Shared report
file Shared/Shared report/index.html
file Shared/Shared report/data/chart.svg #fig
folder Shared/Inner
artifact Shared/Inner/Inner note
file Shared/Inner/Inner note/index.html
project Gamma #q4
artifact Gamma/Gamma doc
file Gamma/Gamma doc/index.html
EOF

check "ada, name shared" "$ada_tok" "q=shared" shared <<'EOF'
folder Alpha/Shared #launch
artifact Alpha/Shared/Shared report
artifact Alpha/Shared/Shared secret
EOF
check "bob, name shared" "$bob_tok" "q=shared" shared <<'EOF'
folder Shared #launch
artifact Shared/Shared report
EOF

check "ada, file path CHART" "$ada_tok" "q=CHART" CHART <<'EOF'
file Alpha/Shared/Shared report/data/chart.svg #fig
EOF
check "bob, file path CHART" "$bob_tok" "q=CHART" CHART <<'EOF'
file Shared/Shared report/data/chart.svg #fig
EOF
check "ada, file path about" "$ada_tok" "q=about" about <<'EOF'
file Alpha/Alpha home/about.html
EOF
check "bob, file path about" "$bob_tok" "q=about" about <<'EOF'
EOF

check "ada, tag fig" "$ada_tok" "tag=fig" --tag fig <<'EOF'
file Alpha/Shared/Shared report/data/chart.svg #fig
file Alpha/Hidden/Hidden page/index.html #fig
EOF
check "bob, tag fig" "$bob_tok" "tag=fig" --tag fig <<'EOF'
file Shared/Shared report/data/chart.svg #fig
file BobProj/Bob notes/index.html #fig
EOF
check "ada, tag launch" "$ada_tok" "tag=launch" --tag launch <<'EOF'
artifact Alpha/Alpha home #launch
folder Alpha/Shared #launch
EOF
check "bob, tag launch" "$bob_tok" "tag=launch" --tag LAUNCH <<'EOF'
folder Shared #launch
EOF
check "ada, tags fig and launch" "$ada_tok" "tag=fig&tag=launch" --tag fig --tag launch <<'EOF'
EOF

check "ada, name page" "$ada_tok" "q=page" page <<'EOF'
artifact Alpha/Hidden/Hidden page
artifact Alpha/ToT2/T2 page
EOF
check "bob, name page (hidden and grant-only)" "$bob_tok" "q=page" page <<'EOF'
EOF
check "ada, name alpha" "$ada_tok" "q=alpha" alpha <<'EOF'
project Alpha
artifact Alpha/Alpha home #launch
EOF
check "bob, name alpha (hidden ancestor)" "$bob_tok" "q=alpha" alpha <<'EOF'
EOF

check "ada, kind project" "$ada_tok" "kind=project" --kind project <<'EOF'
project Alpha
project Beta
project Gamma #q4
EOF
check "bob, kind project" "$bob_tok" "kind=project" --kind project <<'EOF'
project BobProj
project EngProj
project Gamma #q4
EOF
check "bob, kind artifact, name note" "$bob_tok" "kind=artifact&q=note" note --kind artifact <<'EOF'
artifact BobProj/Bob notes
artifact Shared/Inner/Inner note
EOF

check "bob, in Shared" "$bob_tok" "in=$shared" --in "$shared" <<'EOF'
artifact Shared/Shared report
file Shared/Shared report/index.html
file Shared/Shared report/data/chart.svg #fig
folder Shared/Inner
artifact Shared/Inner/Inner note
file Shared/Inner/Inner note/index.html
EOF
check "ada, in Hidden" "$ada_tok" "in=$hidden" --in "$hidden" <<'EOF'
artifact Alpha/Hidden/Hidden page
file Alpha/Hidden/Hidden page/index.html #fig
EOF
status "bob, in Alpha (hidden ancestor) is 404" "$bob_tok" "in=$alpha" 404
status "bob, in Hidden is 404" "$bob_tok" "in=$hidden" 404
status "bob, in Hidden page (grant-only) is 404" "$bob_tok" "in=$hpage" 404
status "bob, in Beta is 404" "$bob_tok" "in=$beta" 404
status "ada, in EngProj is 404" "$ada_tok" "in=$engproj" 404
status "no token is 401" "" "" 401

if [ "$failed" != 0 ]; then
	echo "search-live: FAIL" >&2
	exit 1
fi
echo "search-live: ok"
