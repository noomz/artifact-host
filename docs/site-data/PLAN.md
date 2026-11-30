# Plan: site data

Spec: `docs/site-data/SPEC.md`. Each PR is one §T row. Written 2026-11-30.

## What changes

A protected site whose owner turns data on gets shared JSON documents at `/__ah/data` on its content host. Everyone who may view the page may read and write them. Bodies live in a second SQLite file, `site-data.db`. Writes are compare-and-set, every write gets a per-site `seq`, and pages poll `?since=SEQ`. Bytes count toward the owner's quota.

## Landing order and dependencies

| PR | §T | depends on | branches from |
|---|---|---|---|
| D1 schema, both DB files | T1 | none | feat/site-data |
| D2 data layer + quota | T2 | D1 | D1 |
| D3 content-host routes | T3 | D2 | D2 |
| D4 owner API, CLI, admin | T4 | D3 | D3 |
| D5 lifecycle | T5 | D2 | D2, rebased on D3 |
| D6 docs, demo, live | T6 | D4, D5 | feat/site-data after all |

D3 and D5 run in parallel after D2. D4 waits for D3 because `/v1/sites/{id}/data/{c}` reuses the D3 doc handlers.

Shared writes: D1 owns migration 70 in `internal/meta/migrate.go` and the data-DB migration list. Later PRs that need a main-DB step take 71+, and a data-DB step takes the next number in the data list. D2 and D5 both touch `internal/sites/host.go` (quota admission, delete, move). After any rebase that touches it, run `go test ./internal/sites/ -run Lifecycle`.

Every PR: `go test -p 2 -race -count=1 -timeout 300s ./...` passes, `go vet ./...` is clean, and the lead reviews it before merging into feat/site-data.

## D1 schema, both DB files (T1)

- [x] Depends: none
- [x] Files: `internal/meta/migrate.go`, `internal/meta/sqlite.go`, new `internal/meta/datadb.go`, `internal/domain` (site data flag), `internal/cli/cli.go` (open data DB in `serve`), `deploy/install-proxy-a.sh`, tests
- [x] Change: main migration 70 adds `sites.data` (off by default) and `domain.Site` reads it. `meta.OpenData(path)` opens `site-data.db` with its own connection, `_txlock=immediate`, foreign keys, and its own migration list (step 1: `data_docs` keyed (site_id, collection, id) with rev, seq, body, bytes, updated_at, deleted; `data_sites` per-site next seq, live bytes, live doc count; indexes (site_id, collection, id) and (site_id, seq)). `ah serve` takes `--data-sqlite` / `ARTIFACT_HOST_DATA_SQLITE`, default `site-data.db` beside the main DB path, and closes it on shutdown. Install script backs up `site-data.db*` with `artifact-host.db*`.
- [ ] Result: a copy of the prod main DB opens, records 70, every site reads data off; a fresh `site-data.db` is created and migrated; a second start is a no-op (shown on a step-60 fixture with an old-binary control; prod copy pending, see Live)
- [x] Unit: fresh and pre-70 fixture main DB; data DB fresh, reopen, unknown-step refusal; schema constraints (id and collection checks if done in SQL)
- [ ] Live: run new binary against a copy of the proxy-a DB backup; `sqlite3 .dump` of user tables identical apart from the new column (pending: copying the backup was denied by permission; ran on a seeded step-60 fixture instead, all 15 user tables identical apart from `sites.data`)
- [x] Perf: n/a

## D2 data layer + quota (T2)

- [x] Depends: D1
- [x] Files: `internal/domain/data.go`, `internal/meta/datadb.go`, `internal/meta/quota.go`, `internal/meta/versions.go`, `internal/sites/data.go`, `internal/sites/locks.go`, `internal/sites/reconcile.go`, `internal/sites/lifecycle.go`, `internal/sites/quota.go`, `internal/sites/host.go` (`New` takes the data DB), `internal/cli/cli.go`, tests
- [x] Change: typed ids (collection, doc id, rev, seq, body) parsed at the boundary; CAS put/create/delete in one data-DB transaction that bumps seq and per-site totals; list and feed pages; 410 when `since` is above 0 and below `purged_seq`; per-owner in-process lock held by version admission and data writes; owner usage adds data bytes; reconciler purges tombstones after 30 days and removes rows of sites missing from the main DB. Data-DB step 2 indexes tombstones for the purge and live docs for the list and limit checks; the orphan sweep reads one page and drops at most 10 sites per pass, in chunks.
- [x] Result: owner usage equals S3 version bytes plus `SUM(bytes)` of live docs of their sites (`TestDataQuotaAtBoundary`)
- [x] Unit: two writers with the same rev give one 409; feed under concurrent writes misses nothing; 1 MiB and 10,000-doc and 64-collection boundaries; quota at the boundary with a publish and a data write racing; tombstone purge then old `since` gives 410; orphan sweep
- [x] Live: n/a (no routes yet)
- [x] Perf: CAS put p50 on a site with 10,000 docs, on disk, macOS M4 Max: 0.49 ms through the Host with a quota set, 0.40 ms for the data-DB transaction alone. The rollback-journal commit dominates (WAL 0.11 ms, in memory 0.07 ms); macOS fsync does not flush the drive cache, so Linux on proxy-a will be slower. EXPLAIN: list reads `data_docs_live`, feed `data_docs_feed`, purge `data_docs_tombstones` (`TestDataQueriesUseIndexes`)

## D3 content-host routes (T3)

- [x] Depends: D2
- [x] Files: `internal/httpapi/data.go`, `internal/httpapi/content.go`, `internal/httpapi/datagate.go` (rate limits), `internal/meta/sqlite.go` (`SetSiteData`, which D4's PATCH reuses), `scripts/data-live.sh`, tests. No migration: column 70 is enough.
- [x] Change: I.data routes; V1 404 rules through `domain.Access` / `EffectivePublic`; V3 header and exact-Origin check before any write; V8 limits; V10 headers; body read capped before parse. `serveData` is the doc API with no auth in it, so D4 mounts it under `/v1/sites/{id}/data/` behind a bearer check.
- [ ] Result: two browser tabs on a password-protected site see each other's edits by polling (shown at the protocol level only: `TestDataTwoViewersSeeEachOtherByPolling`, and in `data-live.sh` session B's feed shows session A's writes; the browser demo is D6's)
- [x] Unit: V13 access matrix (password and link sessions, no or unknown cookie, another site's session, expired session and link, password changed and cleared, link revoked, data off, owner and admin bearer, site deleted; every refusal byte-equal to a missing doc's 404) and site or project made public then private again (data kept); CSRF set (no header, `X-AH-Data: 0`, no Origin, wrong Origin, sibling content origin, http, port, `null`, preflight 403 with no CORS headers, nothing stored); renderer origin 404 (`TestDataNotOnRendererOrigin`, `TestRenderNeverServesSiteData`); 409, 410, 413 (`too_large` at 1 MiB + 1, `data_limit`, `quota_exceeded`), 415, 428, 429 paths; gate memory cap
- [x] Live: `scripts/data-live.sh` (ah + MinIO on 19310, ah on 19311) runs every route and every error code over two real password logins: 42 checks pass, including 410 after the reconciler purges a tombstone aged 31 days and 404 with data kept after the site turns public
- [x] Perf: `AH_DATA_PERF=1 go test -run TestDataWritersVsServeLatency ./internal/httpapi`, on-disk DBs, macOS M4 Max (load 9-14 on 14 cores from other work, arms interleaved in each run), 8 runs of 3 s per arm, /s/ owner read p95: 80-106 µs with no writers; 83-98 µs with 4 sessions writing under the V8 gate (35 writes/s, the gate's exact budget), so within noise; 240-280 µs with 4 writers ungated at 880-1,280 writes/s (about 50 sites each at the 20/s cap). The limiter is the main DB's one connection: a block profile shows /s/ reads waiting only in `database/sql.(*DB).conn`, and 4 ungated data readers, which write nothing to the data DB, push p95 to 340-446 µs at 2,900-3,700 req/s. Each data request makes 3 main-DB reads for access (site, chain, session), more than V12's "one indexed lookup"; writers also queue on the per-owner lock

## D4 owner API, CLI, admin (T4)

- [x] Depends: D3
- [x] Files: `internal/httpapi/dataowner.go` (new), `internal/httpapi/data.go` (`dataOpen` shared with D3), `internal/httpapi/server.go`, `internal/httpapi/admin.go` and `templates/dashboard.html`, `internal/sites/data.go`, `internal/sites/host.go` (`PublishIn.Data`), `internal/meta/datadb.go` (`Usage`, `ClearSite`), `internal/domain/data.go`, `internal/cli/data.go` (new), `internal/cli/cli.go`, `scripts/data-owner-live.sh` (new), tests. No migration.
- [x] Change: I.dataowner, I.cli, I.admin; `PATCH /v1/sites/{id}` accepts `data`; `ah publish --data on` sends `Site-Data`, checked before the upload. Status, export, and clear need the right to change the site (`CanWrite`: project owner, owning-team member, admin) and ignore the switch and visibility. The bearer doc routes need V1 and `Access` with the bearer, else the one 404; a write also needs `CanWrite`, else 403; the data gate keys them by user. Clear deletes rows in chunks under the owner lock, and each chunk lowers the site's totals and takes the next seq as `purged_seq` in its own transaction, so every poller gets 410 and reloads even when a clear is cut short (no tombstones). Export reads one list page, then each doc, so it never holds the data DB's one connection while writing to the client; a failure mid-stream aborts the response.
- [x] Result: `ah data on`, write from a page, `ah data export` returns the doc, `ah data clear` frees quota (live, below)
- [x] Unit: owner, team writer, team reader, outsider on every owner route (`TestOwnerDataRoles`); data off and public (`TestOwnerDataSwitchAndPublic`); export streams NDJSON past one page (`TestOwnerDataExportPastOnePage`); clear frees quota, keeps seq rising, sends pollers to 410, also after only its first chunk (`TestOwnerDataClear`, `TestClearSiteChunks` with chunk 1 and 2, `TestClearCutShortResyncs`); admin clear needs CSRF (`TestAdminPOSTRoutesRequireCSRF` now lists the route and compares data bytes; `TestAdminClearData`); CLI end to end and a cut-off export exiting 1 (`TestDataCommand`, `TestDataExportCutOff`); a bad `Site-Data` or `data` value changes nothing. Each new guard was broken on purpose and its test failed (CanWrite on writes, V1 on bearer routes, write right on status, `purged_seq` bump per chunk, per-chunk byte decrement, `post` helper, export paging, CLI copy error).
- [x] Live: `scripts/data-owner-live.sh` (ah + MinIO on 19410, ah on 19411): publish `--data on`, a password session writes from the page, a bearer writes on `/v1`, export and `--collection`, quota usage grows by the status bytes, clear returns it to the value before, the page's old `since` gets 410, `data off` gives the page 404 while status still answers: 16 checks pass
- [x] Perf: n/a

## D5 lifecycle (T5)

- [x] Depends: D2
- [x] Files: `internal/sites/host.go`, `internal/sites/tree.go`, `internal/sites/data.go`, tests
- [x] Change: site delete clears data after the main delete; any path that changes a site's owner admits data bytes under the new owner first or refuses (if none exists, test that it stays refused). Access cut on revoke or public is tested in D3.
- [x] Result: no rows for deleted sites after a restart that interrupted a delete
- [x] Unit: kill between main delete and data delete then reconcile; write racing a delete leaves no rows after reconcile; owner change over quota refused with nothing changed
- [x] Live: delete and move on local stack, row counts checked in both files
- [x] Perf: n/a

## D6 docs, demo, live (T6)

- [x] Depends: D4, D5
- [x] Files: `README.md`, `skill/SKILL.md`, `docs/site-data/demo/index.html` (transcript page), `scripts/data-browser-demo.sh` and `scripts/data-browser-demo.py` (browser proof), `docs/site-data/SPEC.md`
- [x] Change: README "Site data" section and skill section with the fetch snippet; demo transcript page; spec marked as built
- [x] Result: on proxy-a (b64e983, 2026-11-30), two password sessions over HTTPS: A's doc reached B's feed, B's stale write got 409 with A's body, B's next poll saw one change. Browser flow shown on a local stack: `scripts/data-browser-demo.sh OUT_DIR` logs two Chromium contexts in with one password, a line reaches the other tab in about 2 s, a same-line edit gets 409 and "Keep both" stores both texts, data off shows the page's error state, and after `ah data clear` each tab gets one 410, reloads, and keeps polling, 25 checks pass. A control run with the page's edit guard removed fails at "B's poll does not overwrite B's open edit")
- [x] Unit: n/a
- [x] Live: deployed b64e983 to proxy-a 2026-11-30; HTTPS check 23/23 (logins, CAS 409, feed, CSRF 403s, no CORS on OPTIONS, no-store, bearer status, export, data off 404 and back, delete) on a temporary owner-only site under the operator's user, deleted after (204, data status 404). `site-data.db` created in /opt/artifact-host/data. This deploy's backup predates the file; the next deploy's backup is the first to hold it
- [x] Perf: n/a
