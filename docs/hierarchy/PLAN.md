# Plan: hierarchy, tags, search, quota, thumbnails

Spec: `docs/hierarchy/SPEC.md`. Each PR is one §T row. Do not start until the operator says go. Revised 2026-11-27 after two Codex (gpt-6-astra) review rounds; all findings folded in.

## What changes

Sites gain a place in a project → folder tree. Access narrows down that tree, with one grant exception. Any node or file can be tagged. One search endpoint finds them. Publishes count against a per-user or per-team quota; old versions are pruned. A network-less sidecar renders a thumbnail per version.

## Landing order and dependencies

| PR | §T | depends on | branches from |
|---|---|---|---|
| P0 migration framework | T0 | none | main |
| P1 version lifecycle + sizes + prune | T1 | P0 | P0 |
| P2 tree, owner-only | T2 | P0 | P0 |
| P2b Default flag, depth 5 | T2 | P2 | P2 |
| P3 resolver + team projects + visibility | T3 | P2 | P2, rebased on P2b |
| P4 tags | T4 | P1, P3 | P3 after P1 merges |
| P5 search | T5 | P4 | P4 |
| P6 quota | T6 | P1, P3 | P3 after P1 merges |
| P7 thumbnails | T7 | P1, P3 | P3 after P1 merges |
| P8 search thumbnails + docs + live | T8 | P5, P6, P7 | main after all |

P1 and P2 run in parallel after P0. After P3 and P1, P4, P6, P7 run in parallel; P5 waits for P4.

P2 is safe to ship before P3: projects and folders are owner-only and carry no visibility, so it adds no read path. Container visibility, team projects, and every new access rule land together in P3.

Shared writes: each PR appends one entry to the P0 migration list and owns its own `internal/meta/<feature>.go` and `internal/httpapi/<feature>.go`. P1, P2, P6, P7 all change `internal/sites/host.go` publish and delete. After each rebase onto one of them, run the integrated publish/delete suite (`go test ./internal/sites/ -run Lifecycle`), added in P1.

## P0 migration framework (T0)

- [ ] Depends: none
- [ ] Files: `internal/meta/sqlite.go`, `internal/meta/migrate.go`, `internal/meta/migration_test.go`, `deploy/install-proxy-a.sh`
- [ ] Change: `schema_migrations`; today's schema becomes step 1 (idempotent on existing DBs); each step in own transaction; install script builds, stops the container, copies `artifact-host.db*` to a timestamped backup dir, then starts
- [ ] Result: existing prod DB copy opens, records step 1, no data change
- [ ] Unit: fresh DB, pre-change fixture DB, and interrupted step (fail in step N, restart, resumes)
- [ ] Live: run new binary on a copy of the prod DB; `sqlite3 .dump` of user tables identical before and after
- [ ] Perf: n/a

## P1 version lifecycle (T1)

- [x] Depends: P0
- [x] Files: `internal/domain/version.go`, `internal/meta/versions.go`, `internal/blob/` (`List` with sizes), `internal/sites/{lifecycle,locks,reconcile,backfill,retention}.go`, `internal/httpapi` admin backfill route, `internal/cli/cli.go`, `scripts/publish-probe.sh`
- [ ] Change: `seq`, `state`, `lease_until`, `bytes`, `version_files`; per-site lock; publish uploading → committed under lease; prune after promotion behind `ARTIFACT_HOST_PRUNE`; reconciler with abandoned second sweep; resumable inventory backfill
- [ ] Result: per-owner `sum(bytes)` equals `aws s3 ls --recursive --summarize` over their prefixes
- [ ] Unit: Lifecycle suite; failed put, failed delete, kill mid-prune, kill mid-upload, expired lease with late put, two same-site publishes finishing in reverse order end at N, `KEEP_VERSIONS=1`, `KEEP_VERSIONS=0` rejected; legacy failed-upload rows removed
- [ ] Live: local MinIO, publish one site 7 times, 5 version prefixes and rows; kill `ah` mid-upload, restart, orphan removed after reconciler
- [ ] Perf: publish p50 of 200-file tar vs trunk baseline measured first; fail above +20%

## P2 tree, owner-only (T2)

- [ ] Depends: P0
- [ ] Files: `internal/domain/node.go`, `internal/meta/nodes.go`, `internal/sites/tree.go`, `internal/httpapi/tree.go`, `internal/httpapi/server.go` (routes), `internal/cli/cli.go`
- [ ] Change: `nodes` with project owner columns; Default migration; project/folder CRUD; publish headers; move; `deleting` state and recursive delete; user/team delete guards
- [ ] Result: `ah project list` shows Default with every old site; old `ah` binary from main publishes, republishes a moved site (stays in its folder), and lists unchanged
- [ ] Unit: migration on fixture with grants and sessions (all still valid); cycle, cross-owner move, folder outside project rejected; delete user with empty project 409
- [ ] Live: local stack; new binary creates folder, publishes into it, moves site; `/s/` and content-host URLs unchanged
- [ ] Perf: n/a

## P3 resolver + team projects (T3)

Carried from P1/P2 review: reconciler must finish nodes left `deleting` (V13); republish placement (`PlaceArtifact`) must run under the site lock inside commit, not after the version goes live; user endpoint to delete one artifact (V22) missing.

- [ ] Depends: P2
- [ ] Files: `internal/domain/acl.go`, `internal/meta/nodes.go` (chain via recursive CTE), `internal/meta/grants.go`, `internal/sites/*.go`, `internal/httpapi/content.go`, `internal/httpapi/server.go`, `internal/httpapi/grant.go`, `internal/httpapi/admin.go`
- [ ] Change: `Access`, `EffectivePublic`; delete `CanRead(p, Site)`; replace every `site.Visibility == VisPublic` and `HasActiveGrant` routing decision (content.go:164, server.go:349 and all others found by grep); team projects; container visibility; V6 transactional checks; V7 grant rights; V10 scope on project/folder reads; V11 `/v1/sites` candidates and scope from project ownership
- [ ] Result: `grep -rn 'Visibility == domain.VisPublic\|CanRead(' internal --include=*.go | grep -v _test` shows only resolver internals
- [ ] Unit: generated truth table; both hosts × GET/HEAD × bearer/grant/anon × empty content domain; V6 races (grant create vs ancestor edit vs move); admin cannot create grant; `/v1/sites` with non-creator team member, departed creator, sharing inherited from ancestor
- [ ] Live: public site in owner-only folder: anon 404 on content host and `/s/`; add link on that site, anon reads it; sibling still 404; making folder public while site has link rejected 400
- [ ] Perf: `/s/` read p50 with 8-level chain vs trunk; fail above +2 ms

## P4 tags (T4)

- [ ] Depends: P1, P3
- [ ] Files: `internal/domain/tag.go`, `internal/meta/tags.go`, `internal/httpapi/tags.go`, `internal/cli/cli.go`
- [ ] Change: `node_tags`, `file_tags`; routes with `{tag}` last and path in query
- [ ] Result: `ah tag add` on node and file succeeds; non-reader gets 404
- [ ] Unit: limits, normalization (Thai, mixed case), paths with `/`, `%2F`, Unicode, `:`; tag on missing path 400
- [ ] Live: tag file, republish without it (hidden), republish with it (back)
- [ ] Perf: n/a

## P5 search (T5)

- [ ] Depends: P4
- [ ] Files: `internal/meta/search.go`, `internal/httpapi/search.go`, `internal/cli/cli.go`
- [ ] Change: `GET /v1/search`, `ah search`
- [ ] Result: user B never sees user A's names, tags, paths, or counts unless shared through team
- [ ] Unit: scope tests incl. hidden descendants, grant-only access, `in=` on hidden node, untouched pre-upgrade artifact appears once inventory done; >200 results in `ah list` complete
- [ ] Live: two users, two teams, mixed visibility; results equal hand-written expected lists
- [ ] Perf: seed 10k nodes, 50k files; p95 under 50 ms; trunk `GET /v1/sites` baseline first

## P6 quota (T6)

- [ ] Depends: P1, P3
- [ ] Files: `internal/meta/quota.go`, `internal/sites/host.go`, `internal/httpapi/quota.go`, `internal/httpapi/admin.go`, `internal/cli/cli.go`
- [ ] Change: limits; prune-then-admit in `BEGIN IMMEDIATE`; enforcement gated on backfill done
- [ ] Result: over-limit publish 413, no S3 objects written
- [ ] Unit: 20 parallel publishes across 3 projects of one team never exceed; failed prune delete keeps bytes counted
- [ ] Live: 1 MiB team quota; publish until 413; prune frees; next passes
- [ ] Perf: P1 publish probe; fail above +20%

## P7 thumbnails (T7)

- [ ] Depends: P1, P3
- [ ] Files: `internal/render/` (CDP client, interception, worker), `internal/meta/thumbs.go`, `internal/httpapi/thumb.go`, `internal/httpapi/admin.go`, `deploy/docker-compose.yml`, `deploy/install-proxy-a.sh`, `deploy/deploy_test.go`
- [ ] Change: sidecar on internal network; jobs per version; Fetch interception per V19; endpoints; off switch
- [ ] Result: `GET /v1/sites/{id}/thumbnail` returns PNG of the page; `/admin` shows it
- [ ] Unit: interception table (own file, CDN, off-list host, redirect off-list, data URL, ws, worker, popup, loopback, CDP port); per-job caps (201st request, 5th concurrent, 20 MiB) fail; late result after prune or delete discarded and no PNG in S3; off switch hides; `deploy_test.go` asserts sidecar has no env_file, volumes, ports, network is internal, Chromium flags present
- [ ] Live: page that loads `https://example.com/x.png`, opens a WebSocket to `ws://ah:8080`, and calls `fetch('http://169.254.169.254/')`: thumbnail renders, all three fail; page firing 1000 CDN fetches: `/healthz` and publish p50 stay within 2x baseline during render; renderer stopped, publish still 200; revoke access, thumbnail 404 in Chrome
- [ ] Perf: render time and sidecar RSS on proxy-a; fail if idle RSS above 400 MiB `?`
- [ ] Review-gated: operator reviews before merge (new service rendering untrusted HTML)

## P8 search thumbnails + docs + live (T8)

- [ ] Depends: P5, P6, P7
- [ ] Files: `internal/httpapi/search.go`, `README.md`, `skill/SKILL.md`, `AGENTS.md`
- [ ] Live: deploy to proxy-a (operator go required), rerun P2 to P7 live checks over HTTPS
- [ ] After rollback window (operator call): set `ARTIFACT_HOST_PRUNE=on`, confirm prune converges to N on proxy-a
