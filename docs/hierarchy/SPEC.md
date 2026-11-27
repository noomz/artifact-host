# Hierarchy, tags, search, quota, thumbnails

## §G

Let owners organize artifacts as project → folder → artifact → files, restrict access at any level, tag any level, find things by name and tag, see a thumbnail of each artifact, and stay inside a storage quota per user or team.

## §C

- Existing site IDs, `/s/{id}/` and content-host URLs, tokens, grants, and publish flows keep working. Old CLIs keep working unchanged (V17).
- Artifact = today's site. Files = files of its current version. No new file identity beyond `(site_id, path)`.
- Permissions narrow only (user 2026-11-27): child may be stricter than parent, never more open. Files inherit their artifact; no per-file ACL, because a site's own pages fetch its files.
- One named exception (user 2026-11-27, after review): a password or link grant on an artifact opens that artifact even when an ancestor restricts it. Never siblings, folders, or project. Reason: without it, one page in a private project cannot be shared.
- Search starts from items I own or items shared with my teams (user 2026-11-27). Root SPEC V3 stands: other users' public items stay out.
- Quota: project owned by exactly one user or one team; owner pays for bytes of all stored versions; versions beyond retention count pruned from S3 (user 2026-11-27).
- Thumbnails: headless Chromium sidecar; shown through API, CLI JSON, `/admin` (user 2026-11-27). No new browse UI.
- S3 bucket stays private. Thumbnails served through HTTP process with artifact ACL.
- Private-sharing V4, V5, V13, V14, V16, V20 and root V3 keep holding, restated here where hierarchy changes them.
- `?` items need user confirmation before their task starts.

Data shape:

- `nodes(id, kind, parent_id, project_id, name, visibility, team_id, thumbnails, state)`. `kind` = `project|folder|artifact`. Artifact node id = site id. `state` = `live|deleting`.
- Project node only: `owner_user_id` FK users, `owner_team_id` FK teams, CHECK exactly one set; both NULL on other kinds. `team_id` stays sharing team, never owner.
- `sites.owner_id` kept as creator for compatibility; ownership and billing come from project only.
- `versions` gains `seq` (per-site, monotonic, never reused; counter in `version_seq`), `state` (`uploading|committed|pruning|abandoned`, legal moves in one table `domain.CanMove`), `lease_until`, `bytes` (NULL = inventory not done), `created_at`, `state_at`. `version_files(version_id, path, size, content_type)`.
- Tags: `node_tags(node_id, tag)`, `file_tags(site_id, path, tag)`.
- Access = one pure resolver `domain.Access(p, chain, grant)` over ancestor chain. Every visibility decision calls it or `EffectivePublic(chain)`, never a site's own `Visibility` field.

## §I

- `I.project`: `POST|GET /v1/projects` (JSON `owner_team_id` for a team-owned project; `team_id` is always the sharing team), `PATCH|DELETE /v1/projects/{id}`. CLI `ah project create NAME [--team T] [--visibility V]` (`--team` = owning team), `ah project list`, `ah project rename|delete`. `DELETE /v1/sites/{id}` deletes one artifact (writer per V7).
- `I.folder`: `POST /v1/projects/{id}/folders` JSON `{"name","parent_id"}`, `GET|PATCH|DELETE /v1/folders/{id}`. CLI `ah folder create PROJECT NAME [--parent F]`.
- `I.publish`: `POST /v1/sites` optional headers `Project-Id`, `Folder-Id`, `Thumbnails: on|off`. CLI `ah publish --project P [--folder F] [--no-thumbnail|--thumbnail]`.
- `I.move`: `PATCH /v1/sites/{id}` and `PATCH /v1/folders/{id}` accept `parent_id`. CLI `ah move ID --to NODE`.
- `I.visibility`: `PATCH` on any node accepts `visibility` (`public|team|owner|inherit`; `inherit` only on project and folder) and `team_id`. Omitted field = unchanged.
- `I.tag`: `PUT|DELETE /v1/nodes/{id}/tags/{tag}`; files `PUT|DELETE /v1/sites/{id}/file-tags/{tag}?path=P`. CLI `ah tag add|rm ID [--path P] TAG...`.
- `I.search`: `GET /v1/search?q=&tag=&kind=&in=&cursor=` returns projects, folders, artifacts, files with `path`, `tags`, `thumbnail_url`. CLI `ah search [TEXT] [--tag T]... [--kind K] [--in NODE]`.
- `I.list`: `GET /v1/sites` and `ah list` keep filters `name`, `visibility`, `scope`, full JSON array, same fields. Not rebuilt on search.
- `I.quota`: `GET /v1/quota` usage and limit for me and my teams. Admin sets limit at `/admin` and `PUT /v1/quotas/{user|team}/{id}`. CLI `ah quota`. Config `ARTIFACT_HOST_DEFAULT_QUOTA`, `ARTIFACT_HOST_KEEP_VERSIONS` (≥1, default 5), `ARTIFACT_HOST_PRUNE` (`off` default until rollback window closes, then `on`).
- `I.thumb`: `GET /v1/sites/{id}/thumbnail` bearer; `GET /admin/thumbs/{id}` admin session. `thumbnails` setting `on|off|inherit` on any node through `PATCH`. Config `ARTIFACT_HOST_RENDERER_URL` (empty disables).
- `I.admin`: `/admin` site list shows project/folder path, tags, thumbnail; separate Quotas section shows usage vs limit per user and team with a set form. Admin `GET /v1/quota` lists every user and team. Quota sizes accept bytes or whole KiB/MiB/GiB/TiB; `PUT` body `{"bytes": N | "1GiB" | null}` (null = default).
- `I.deploy`: renderer sidecar `chromedp/headless-shell` in `deploy/docker-compose.yml` on `internal: true` network; DB file backup (stop, copy, start) before upgrade in `deploy/install-proxy-a.sh`.

## §V

- V1: Migration puts every existing site in one `Default` project per site owner (`owner_user_id` = `sites.owner_id`), project visibility `inherit`, site visibility, team, grants, sessions unchanged. Every existing site reads, lists, republishes exactly as before. IDs and URLs unchanged. Migration only adds tables and columns; never rebuilds `sites`.
- V2: Tree shape: project has no parent; folder parent is project or folder in same project; artifact parent is project or folder. Cycles, cross-project moves of folders, and moves to a project with another owner rejected 400; a target node the caller cannot see gives 404, so ids do not leak. Max folder depth 5 (user 2026-11-27). Default project (user 2026-11-27): one per owner user, marked by flag `is_default`, permanent; rename and delete give 409; name `Default` reserved for it; admin user delete removes it only when empty. Teams have no Default.
- V3: Visibility `public`, `team`, `owner`, or `inherit` (no restriction from this level; projects and folders only). Principal satisfies node iff satisfies every explicit visibility on node and all ancestors. `owner` satisfied by project owner user or, for team project, any member of owning team. `team` satisfied by owner or members of that node's `team_id`. Admin reads all. `EffectivePublic(chain)` = every explicit visibility on chain is `public`.
- V4: Grant exception: active password or link session on artifact A satisfies A and all its ancestors for reads of A only. Checked against DB every request (private-sharing V3). Never reveals or opens siblings, folders, project, search results, or listings.
- V5: Content host, `/s/` redirect (private-sharing V13), public headers (private-sharing V20), and `HasActiveGrant`-based routing decide "public" by `EffectivePublic(chain)`, not `sites.visibility`. Artifact effectively public: served anonymously on content host. Restricted by ancestor only: anonymous gets 404 on content host and `/s/` unless V4 grant. Artifact's own visibility denying keeps today's 401/403 on `/s/` (private-sharing V13). `/s/` with empty content domain applies V3 too.
- V6: Grants rejected 400 on effectively public artifact. Any visibility change, move, or publish that would make an artifact with active grant effectively public rejected 400 until grants removed. Grant creation and these transitions check the subtree and chain inside one `BEGIN IMMEDIATE` transaction, so neither can slip past the other (extends private-sharing V14).
- V7: Write (publish, rename, move, tag, set visibility, delete) allowed to project owner user, or any member of owning team for team project, or admin. Grant create: project owner user, or owning team member for team project; never admin. Admin may clear password and revoke links only, through `/admin` (API grant routes stay 403 for admin, private-sharing V4). Admin and owning-team members may rename (extends root V5). Artifact visibility stays in `sites.visibility`; `nodes.visibility` NULL for artifacts. `/v1/sites?visibility=` filters the artifact's own visibility. Team created-project: any team member may create project owned by that team.
- V8: User delete rejected 409 (`/admin` message points to `DELETE /v1/projects/{id}?recursive=true` with admin token) while it owns any project (empty included) or is `sites.owner_id` of any site. Team delete rejected 409 while it owns any project or is `team_id` on any node or site.
- V9: Tag: trimmed, lowercased, 1 to 50 Unicode chars, no `/` or control chars. At most 20 tags per node or file; 21st gives 409; re-adding an existing tag is a no-op. Tag writes return `{"tags":[...]}`. Tree responses carry `tags` per node and `file_tags` (path → tags) per artifact. Removing a hidden file tag allowed. File tag path normalized by `CleanPath`, must exist in current committed version. File tags keyed by `(site_id, path)`, kept across republish; hidden while path absent from current version, restored if it returns `?`.
- V10: Discovery scope: candidate = node with `Access` (no grant) true AND (project owned by me or my team, OR chain has explicit `team` visibility with a team of mine). Grants never add candidates. Same scope gates search, `GET /v1/projects`, `GET /v1/folders/{id}`, project/folder children, and `in=`; non-candidate gives 404. Scope applied before name/tag match, pagination, counts, and tag lists. Files: current committed version with complete inventory only. Name match case-insensitive substring; multiple `tag` AND. Each item once. Cursor pages, max 200.
- V11: `GET /v1/sites` keeps response shape and filters; candidates = V10 scope over artifacts. `scope=owned`: project owned by me (user). `scope=team`: project owned by a team of mine, or shared through explicit `team` visibility on chain with a team of mine. Creator field alone never makes a site owned. Ships in P3 with the resolver.
- V12: Version lifecycle: row inserted `uploading` with next `seq` and `lease_until`; S3 puts while uploader renews lease; one transaction sets `committed` and current only if row still `uploading` with its lease. Prune selects only `committed` non-current versions beyond newest N by `seq`, marks them `pruning` in a transaction, deletes S3 prefix `{site}/{version}/` and `{site}/_thumb/{version}.png`, then rows. Publish admission and commit, prune, render commit, backfill, reconciler steps, and delete of one site run under a per-site lock in the `ah` process (V16 guarantees one process). S3 puts run outside the lock, under the lease; delete cancels and waits for in-flight puts of that site first. Prune runs after every promotion when `ARTIFACT_HOST_PRUNE=on`. Legacy: migration marks every row `committed` with `seq` from rowid order; inventory backfill deletes legacy rows whose S3 prefix is empty. Prune skips a site until its inventory is done.
- V13: Reconciler at startup and every 10 minutes: `uploading` with expired lease → mark `abandoned`, delete prefix; `abandoned` older than 1 hour → delete prefix again (catches late puts), then row; `pruning` → finish delete; committed versions beyond N → prune (when enabled); `deleting` nodes → finish delete. All steps idempotent.
- V14: Usage of owner = sum of `versions.bytes` in states `uploading|committed|pruning|abandoned` over their projects. Bytes leave usage only after S3 delete confirmed. Publish order under site lock: prune non-current committed versions beyond N-1 (never current; with N=1 none remain besides current); then in one `BEGIN IMMEDIATE` transaction admit iff usage (current included) + new bytes ≤ limit and insert `uploading` row with bytes; else 413 `quota_exceeded` and no S3 writes; after promotion prune to N. Thumbnails not counted `?`.
- V15: Inventory backfill lists S3 per legacy version and writes `version_files` (path, size, content type from path, as publish always stored) and `bytes`, resumable, marks each version done. Runs every reconciler pass; `POST /v1/admin/backfill-sizes` (admin) and `ah admin backfill-sizes` trigger a pass. Until every version done, quota reported but not enforced. Until a version is done, its files are absent from search and file tags on it rejected 409. Unknown size never counts as zero for enforcement.
- V16: Migrations recorded in `schema_migrations`, each in own transaction. Install script builds the new image, stops the container, copies `artifact-host.db*` to `/opt/artifact-host/backups/<UTC time>/`, then starts the new container (image has no `sqlite3`). One `ah` process per DB. Rollback = restore backup and previous image; safe because `ARTIFACT_HOST_PRUNE` stays `off` until operator closes the rollback window, so no S3 version the backup references is gone.
- V17: Republish without `Project-Id`/`Folder-Id` keeps artifact's parent. New artifact without either goes to publisher's Default project (created on demand). `Folder-Id` not in given `Project-Id` rejected 400. `Thumbnails` header persists on artifact node; omitted = unchanged.
- V18: Thumbnail effective setting = nearest explicit `on|off` on node or ancestors, default `on`. `off` stops new renders and hides existing thumbnail. Empty `ARTIFACT_HOST_RENDERER_URL` turns feature off; publish never fails or waits on renderer.
- V19: Renderer isolation. Sidecar has no app credentials, no DB or data mount, no Docker socket, no published port, and sits on an `internal: true` network shared only with `ah`, with no route out. Chromium starts with `--proxy-server=127.0.0.1:9 --proxy-bypass-list=<-loopback>` and `--host-resolver-rules="MAP * ~NOTFOUND"`, so any traffic interception misses (WebSocket, loopback, CDP port, `ah`) fails. `ah` auto-attaches to every target (frames, workers, popups) and enables CDP `Fetch` on each; popups closed; service workers disabled. Job's synthetic origin `https://{id}.render.invalid/` fulfilled by `ah` from S3 for the pinned version. GET to exact origins in `docs/private-sharing/SPEC.md` §V12 CDN list (`https`, port 443) fetched by `ah`, redirects only to listed origins. Everything else failed. Per job: at most 200 requests, 4 concurrent fetches, 20 MiB total, 5 MiB per response, streamed not buffered past cap, all cancelled at job end. One job at a time, fresh browser context, 15 s timeout, memory limit in compose. No credential, cookie, or token exists in the browser.
- V20: Render job pinned to `(site, version)`. Result PNG 1280x800 at most 512 KiB. PNG put and commit run under the site lock, only if version still `committed` and node `live`; else discarded. Delete and prune take the same lock and cancel the site's render job first, so no PNG lands after delete.
- V21: Thumbnail endpoints check current `Access` and effective setting every request, send `Cache-Control: private, no-store`. No token in thumbnail URLs.
- V22: Delete project, folder, or artifact: nodes marked `deleting` in one transaction (subtree); publish, move, tag, grant, and render commit on `deleting` nodes rejected; then S3 prefixes, then rows (private-sharing V16). Non-empty project or folder needs `recursive=true`, else 409.
- V23: Tests cover migration on pre-change DB fixture with grants and sessions, resolver truth table (visibility per level × principal kind × grant), effective-public on both hosts (GET, HEAD, bearer, grant, anonymous, empty content domain), V6 races, cross-owner move, tag limits and leaks, search scope (names, tags, paths, counts, grant-only), quota race across projects of one owner, failed put and failed delete, prune and reconciler crash, renderer egress block, thumbnail revocation in a real browser, old CLI publish and list, `KEEP_VERSIONS=1`, concurrent same-site publishes finishing in reverse order, expired lease with late put, untouched pre-upgrade artifact in search and tags, non-creator team member and departed creator in `/v1/sites`, renderer request flood with API still responsive.

## §T

| id | status | task | cites |
|---|---|---|---|
| T0 | . | Migration framework, `schema_migrations`, DB backup in install script | V16 |
| T1 | . | Version lifecycle, leases, site lock, inventory backfill, prune (off by default), reconciler | V12,V13,V15,V16 |
| T2 | . | `nodes` tree, projects, folders, Default migration, publish into folder, move, delete; owner-only, no container visibility yet | V1,V2,V8,V17,V22,I.project,I.folder,I.publish,I.move |
| T3 | . | Team projects; resolver; migrate every visibility decision; container visibility; grant rules; `/v1/sites` candidates | V3,V4,V5,V6,V7,V10,V11,I.visibility,I.list |
| T4 | . | Tags on nodes and files | V9,I.tag |
| T5 | . | Search | V10,I.search |
| T6 | . | Quota admission, limits, `ah quota`, admin | V14,V15,I.quota,I.admin |
| T7 | . | Renderer sidecar, job worker, interception, thumbnail endpoints, off switch | V18,V19,V20,V21,I.thumb,I.deploy |
| T8 | . | `thumbnail_url` in search and list; README, skill; deploy; live verify | V23 |

## §B

| id | date | cause | fix |
|---|---|---|---|
