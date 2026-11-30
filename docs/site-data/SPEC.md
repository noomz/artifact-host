# Site data: shared documents for protected pages

## §G

Let a protected page save, load, and update JSON documents shared by everyone allowed to view it (e.g. friends with the password keep ad-hoc transcripts together), without data leaving the host.

## §C

- Data belongs to a site, not a version: republish keeps it, prune never touches it, site delete removes it.
- Only `owner` or `team` sites, and only after owner turns data on for that site (user 2026-11-30). Public sites never serve data, even if set on.
- Who may read and write = who may view the page now: password or link session on content host; owner and team members by bearer on `/v1`. Checked against DB every request (private-sharing V3). No per-viewer accounts; viewers stay anonymous inside a grant.
- Page talks only to its own content host (`/__ah/data/`), so private-sharing V12 CSP (`connect-src 'self'`, `form-action 'none'`) stays unchanged.
- Live sync by polling a change feed (user 2026-11-30). No server push in v1.
- Stale writes rejected, never last-write-wins (user 2026-11-30).
- Bytes count toward owner's storage quota (hierarchy V14) (user 2026-11-30).
- Storage: SQLite rows, body as JSON text, in own file `site-data.db` beside main DB (user 2026-11-30). Reason: one data-DB transaction gives rev check and change seq together; docs ≤1 MiB; main DB and its backups stay small; data traffic does not queue on main DB's one connection. Main DB keeps only per-site `data` on/off. Backups copy both files.
- Speech-to-text, audio, and file uploads out of scope; page does capture in browser, server stores text only.

Why a CSRF guard although cookie is `__Host-`, `SameSite=Lax`: every content host shares registrable domain `noomz.space`, so a hostile page on a sibling site is same-site and its requests carry the cookie (private-sharing accepted risk). Custom header forces a CORS preflight; ah sends no CORS headers, so preflight fails cross-origin.

## §I

- `I.data`: content host `https://{id}.u.artifacts.noomz.space/__ah/data/`. Every request needs header `X-AH-Data: 1`; writes need `Content-Type: application/json`.
  - `GET /__ah/data/{c}` lists docs `{items:[{id,rev,bytes,updated_at}], next_cursor}`, page 200, by id.
  - `GET /__ah/data/{c}?since=SEQ` change feed `{changes:[{id,rev,deleted,seq}], seq}`, oldest first, max 500; client polls with returned `seq`. `since=0` gives everything still present plus tombstones kept.
  - `GET /__ah/data/{c}/{id}` body, `ETag: "rev"`.
  - `PUT /__ah/data/{c}/{id}` create (`If-None-Match: *`) or replace (`If-Match: "rev"`); returns `{id,rev,seq}`, 201 or 200.
  - `POST /__ah/data/{c}` create with server id.
  - `DELETE /__ah/data/{c}/{id}` with `If-Match: "rev"`; leaves tombstone.
  - Errors: 409 `conflict` with current `{id,rev,body}` on stale rev or create over existing; 404 when data off, site public, no access, or no doc (indistinguishable); 413 `quota_exceeded` / `too_large`; 429 + `Retry-After`.
- `I.dataowner`: bearer, owner or team writer. `PATCH /v1/sites/{id}` `{"data":"on|off"}`. `GET /v1/sites/{id}/data` usage, doc count, collections. `GET /v1/sites/{id}/data/export` NDJSON of live docs. `DELETE /v1/sites/{id}/data[?collection=c]` clears and returns the status. Clear writes no tombstones: it deletes the rows in chunks, and each chunk frees their bytes and takes the next seq as `purged_seq`, so every poller of the site, any collection, gets 410 and reloads, also after a clear cut short. Status, export, and clear answer whatever the switch and visibility say. Same read/write doc routes as I.data under `/v1/sites/{id}/data/{c}/...` for agents and scripts: read needs `Access` with the bearer, write needs owner or team writer (403 for a reader). Collection name `export` is reserved (V6) so it never clashes with the export route.
- `I.cli`: `ah data on|off SITE_ID`, `ah data status SITE_ID`, `ah data export SITE_ID [--collection C] > file`, `ah data clear SITE_ID [--collection C]`. `ah publish --data on`.
- `I.admin`: `/admin` site list shows data on/off and bytes; admin can clear a site's data.
- No JS helper served by ah (user 2026-11-30). README and skill carry a short fetch snippet (list, get, put with `If-Match`, poll `since`).

## §V

- V1: Data endpoints answer only when site live, data `on`, and site effectively not public (hierarchy V5 `EffectivePublic` false). Otherwise 404 for every route, same body as no doc; data kept until owner clears or site deleted.
- V2: Access = hierarchy `Access(actor, chain, grant)` for the site, read every request. Grant session (password or link) on content host, or bearer of owner/team member on `/v1`. A grant opens data of that site only (hierarchy V4). Password change or link revoke ends data access on next request.
- V3: CSRF: every content-host data request needs `X-AH-Data: 1` and, for non-GET, `Origin` equal to the site's own content origin exactly. No `Access-Control-Allow-*` header ever sent. Missing or wrong → 403 before any DB write.
- V4: Writes are compare-and-set in one transaction: create only if id absent (tombstone counts absent), replace/delete only if stored rev equals `If-Match`. Rev = opaque random per write. Each write takes next per-site `seq`; feed returns changes with `seq` > since in order, so a poller that keeps last `seq` misses nothing.
- V5: Tombstones kept 30 days, then purged by reconciler; Site keeps `purged_seq`, highest seq of a purged tombstone; `since` < `purged_seq` → 410 `resync`, client reloads list (user 2026-11-30).
- V6: Limits: body valid JSON ≤ 1 MiB; ids `[A-Za-z0-9._-]{1,128}`, collection `[a-z0-9_-]{1,64}` except `export`; ≤ 10,000 live docs and ≤ 64 collections per site. Body streamed with cap, rejected 413 `too_large` before parse past cap.
- V7: Quota: owner usage (hierarchy V14) = main-DB usage + live doc bytes of owner's sites (per-site totals kept in data DB, updated in same transaction as each write). Two files share no transaction, so version admission and data writes both hold one in-process lock per owner across read-check-write; ah is one process. Data write admitted iff new bytes ≤ old bytes or usage − old bytes + new bytes ≤ limit, else 413 `quota_exceeded`, nothing stored; so an owner over limit can still shrink. Delete and clear free bytes at once. Enforcement follows hierarchy V15 (limit set and inventory done).
- V8: Rate: per site and viewer key (grant session id, else bearer user) 10 req/s burst 30 for reads, 2 writes/s burst 20; per site 20 writes/s total. Over → 429 `Retry-After`. Client IP (trusted-proxy rule) only for requests with no session.
- V9: Renderer never reads data: render origin `{id}.render.invalid` is served only from the version in S3 (hierarchy V19), so `/__ah/data` there is 404. Thumbnails show page as first loaded with no data.
- V10: Responses `Cache-Control: private, no-store`, `X-Content-Type-Options: nosniff`, `Content-Type: application/json`. Bodies never logged. nginx content conf must not log `/__ah/data` request bodies (it logs none today).
- V11: Site delete removes site's data rows after main-DB delete; reconciler removes data rows whose site id no longer exists in main DB, so crash between the two converges. Delete holds owner lock across main-DB delete and drop, so a racing write either lands before (dropped) or finds no site. No path changes a site's owner today (moves across owners refused, hierarchy V6); a future one must take both owners' locks and admit data bytes under new owner's quota first or refuse (user 2026-11-30).
- V12: Data DB has its own one-writer connection, so data traffic never queues `/s/` reads on main DB. Access check per request still reads main DB (V2): site, chain, active grant, session, each indexed; D3 measured `/s/` p95 unchanged under rate-limited writers. Each data query bounded: list ≤200 and feed ≤500 rows per page, served from indexes (site, collection, id) and (site, collection, seq); V8 caps each viewer's share.
- V13: Tests: access matrix (grant kinds, revoked password, expired link, bearer owner/team/outsider, public site, data off), CSRF (no header, wrong Origin, sibling content origin, preflight gets no CORS), CAS races (two writers same rev → one 409), feed completeness under concurrent writes, limits and quota at boundary, rate limits, site delete and move, renderer 404, a real-browser two-tab demo over password.

## §T

| id | status | task | cites |
|---|---|---|---|
| T1 | x | Schema: main DB `sites.data` on/off (migration id 70). Data DB `site-data.db` with own migration list from 1: `data_docs` (site, collection, id, rev, seq, body, bytes, updated_at, deleted), per-site seq and byte totals. `install-proxy-a.sh` backs up `site-data.db*` with main DB | V4,V6,V12 |
| T2 | x | Domain + meta: CAS writes, feed, tombstone purge, orphan sweep, per-owner quota lock shared with version admission, usage incl. data | V4,V5,V7,V11 |
| T3 | x | Content-host `/__ah/data` routes, CSRF guard, rate limits, headers | V1,V2,V3,V8,V10,I.data |
| T4 | x | Owner API, CLI `ah data`, `--data` on publish, /admin column + clear | I.dataowner,I.cli,I.admin |
| T5 | x | Lifecycle: delete, move, visibility→public, password/link revoke | V1,V2,V11 |
| T6 | x | Docs (README, skill, fetch snippet), demo transcript page, real-browser two-tab proof on a local stack (`scripts/data-browser-demo.sh`). Live check on proxy-a passed 2026-11-30 (b64e983) | V13,I.js |

## §B

| id | date | cause | fix |
|---|---|---|---|
