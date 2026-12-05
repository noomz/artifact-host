# artifact-host

Self-hosted static host for HTML that agents make. Claude, Codex, and Pi can already render a page locally or on a vendor URL. Those shares stay on that vendor. This process serves the files from your S3 bucket and your ACL.

Visibility is `public`, `owner` (one user), or `team`. Agents publish through the `ah` CLI or `POST /v1/sites`.

## Run

Go 1.23. Needs SQLite on disk and an S3 bucket. MinIO (image `cgr.dev/chainguard/minio`; `quay.io/minio/minio` refuses pulls) is enough locally:

```bash
docker compose up -d
aws --endpoint-url http://localhost:9000 s3 mb s3://artifacts
export AWS_ACCESS_KEY_ID=minio AWS_SECRET_ACCESS_KEY=miniopass AWS_REGION=us-east-1
export ARTIFACT_HOST_ADMIN_TOKEN=$(openssl rand -hex 32)
export ARTIFACT_HOST_S3_BUCKET=artifacts
export ARTIFACT_HOST_S3_ENDPOINT=http://localhost:9000
go run ./cmd/ah serve --listen :8080 --base-url http://localhost:8080
```

```bash
export ARTIFACT_HOST_URL=http://localhost:8080
ah user add ada          # prints id + token; save the token
export ARTIFACT_HOST_TOKEN=...
ah publish --name "Hello" --visibility public ./testdata/hello
ah list --scope owned --name hello
ah rename SITE_ID "New name"
```

`GET` the returned `url`. Owner and team sites need the account token on read: `Authorization: Bearer <token>`, or HTTP Basic with the token as the password (`curl -u anything:<token>`; the username is ignored). Basic works only on reads (`GET`, `HEAD`), never on a write and never on `/admin`, and otherwise reads exactly like the bearer token. It is for scripts: the server never sends a `WWW-Authenticate` challenge, so a browser does not prompt for the token. A `/s/` read that a token identifies gets `Cache-Control: no-store`. Names are optional, need not be unique, and do not change URLs. Names are trimmed and limited to 200 Unicode characters. Use `ah rename SITE_ID ""` to clear one. Republish with `--site SITE_ID` and omit `--name` to preserve its name. Omit `--visibility` to keep its current visibility and team. A new site without `--visibility` is public.

`ah list` returns your sites and team-visible sites shared with your teams. Filter by `--name` (case-insensitive substring), `--visibility public|owner|team`, or `--scope all|owned|team`. Team scope includes your own team-visible sites when you are a member of that team. Results are JSON.

Admin UI is `/admin` (login with the admin token). Sessions are random ids, not the admin token. Create users, rotate tokens, teams, delete sites. New tokens are shown once on the POST response. The site list shows each site's password and share-link state, and admin can clear a password or revoke a link, but cannot read or create them. When `ARTIFACT_HOST_CONTENT_DOMAIN` is set, browsers never read a page on the `/admin` hostname: anonymous visits to `/s/SITE_ID/` on a public site, or on a site with a password or link, redirect to the site's own content host (see Private sharing). Only bearer reads, and owner or team sites without a grant, stay on `/s/`, and those pages get `Content-Security-Policy: sandbox` so they cannot use the admin cookie.

## Private sharing

An `owner` or `team` site can also be opened in any browser, without an account, by password, by share link, or both. These are grants on the site, not visibility values. Public sites cannot have grants.

```bash
ah password set SITE_ID            # prompts; or: printf %s "$PW" | ah password set SITE_ID --stdin
ah password clear SITE_ID
ah link create SITE_ID --label "Review" --expires 7d   # prints the URL once
ah link revoke SITE_ID LINK_ID
ah access SITE_ID                  # has_password, links, content_url
```

Public sites and sites with a grant are served from their own host, `https://SITE_ID.u.artifacts.noomz.space/`, set by `ARTIFACT_HOST_CONTENT_DOMAIN` (empty turns the feature off and keeps every page on `/s/`). Anyone can read a public site there, with no login. Pages on the content host get a CSP that allows only their own files plus a few fixed CDNs (jsDelivr, unpkg, cdnjs, esm.sh, Google Fonts) and blocks forms, so inline other assets and use relative links. Viewers of a protected site there see a password form or a share-link page with a Continue button, then get a 24-hour session cookie. A script can skip the form: send the site password or a share link's token as the HTTP Basic password on the content host (`curl -K ~/.site-curlrc https://SITE_ID.u.artifacts.noomz.space/`, with the secret in a `chmod 600` curl config file as `user = "x:SECRET"`, quoted so a password with spaces works (write a `"` in it as `\"` and a `\` as `\\`), which keeps it off the command line and out of shell history; `curl -u x:SECRET` works too. curl `--trace` still records the header). It reads pages of that site only, never writes and never site data, and stores no session. The secret itself is still a full viewer secret: through the form or link page it opens a normal session, with that session's data access. A wrong one is 401, with no browser prompt. Every password check shares the form's attempt limit (429 when exceeded); a verified password is cached in memory for up to 10 minutes, and a password change ends it on the next request. A link session never outlives the link. Links expire after 7 days by default, at most 365 days. Changing the password ends password sessions only; revoking a link ends that link's sessions only. Both take effect on the next request. Anonymous visits to `/s/SITE_ID/` on a public or granted site redirect (302) to the content host, same path and query. Bearer and Basic reads on `/s/` stay on `/s/`.

The password is never a flag value, and neither the password nor the link token is stored or logged in plain text. Only the site owner can set grants. Team members cannot. Password attempts are limited to 5 failures per 15 minutes per site and IP. The IP is the peer address, or the last `X-Forwarded-For` entry when the peer is listed in `ARTIFACT_HOST_TRUSTED_PROXIES` (CIDRs or IPs, comma-separated). Empty means `X-Forwarded-For` is ignored. `deploy/docker-compose.yml` pins its networks and trusts only the default network's gateway, which is where nginx's requests come from.

## Site data

A page on an `owner` or `team` site can keep JSON documents that everyone who may view the page can read and change. For example, friends who share one password can keep a transcript together on one page. The documents belong to the site, not to a version. A republish keeps them, and deleting the site deletes them.

Data works only when all of these are true:

- The site is `owner` or `team`, and no project or folder above it makes it public. A public site never serves data, even with data on.
- The owner turned data on for the site. It is off by default.
- The caller may view the page now. On the content host, that is a password or link session. On `/v1`, that is the account token of the owner or a team member (bearer, or Basic on reads). Access is checked on every request, so a password change or a link revoke ends data access on the next request.

Viewers have no accounts. Everyone with the password reads and writes the same documents.

```bash
ah publish --visibility owner --data on ./site   # also works with --site SITE_ID
ah data on SITE_ID
ah data status SITE_ID                           # data, docs, bytes, collections
ah data export SITE_ID --collection lines > lines.ndjson
ah data clear SITE_ID                            # add --collection C to clear one collection
ah data off SITE_ID                              # pages get 404; documents stay until you clear them
```

Status, export, and clear work whether data is on or off. The site list in `/admin` shows each site's data switch and bytes, and admin can clear a site's data.

### Limits

- A document is valid JSON of at most 1 MiB.
- A document id is 1 to 128 characters from `A-Z a-z 0-9 . _ -`. A collection name is 1 to 64 characters from `a-z 0-9 _ -`, and `export` is reserved.
- A site holds at most 10,000 live documents in at most 64 collections.
- Document bytes count toward the owner's quota, the same as site versions (`ah quota`). A write that would go over the limit fails with 413 `quota_exceeded` and stores nothing. A write that makes a document no larger is never refused for quota.
- Each viewer may make 10 reads a second after a burst of 30, and 2 writes a second after a burst of 20. A site takes at most 20 writes a second in total. Past that the server answers 429 with `Retry-After`.
- A deleted document leaves a tombstone for 30 days, so pollers see the delete.

### Use data from a page

The page calls its own content host at `/__ah/data/COLLECTION`. Every request needs the header `X-AH-Data: 1`, which you set by hand. Writes also need `Content-Type: application/json`. The server refuses a write whose `Origin` is not the site's own content host. A same-origin `fetch` sends `Origin` by itself. ah sends no CORS headers, so a page on another site cannot call these routes. The content CSP sets `connect-src 'self'`, so `fetch` and XHR from the page reach only the site's own host.

| Request | Answer |
| --- | --- |
| `GET /__ah/data/C` | 200 `{items:[{id,rev,bytes,updated_at}], next_cursor}`, 200 items a page in id order; pass `?cursor=` for the next page |
| `GET /__ah/data/C?since=SEQ` | 200 `{changes:[{id,rev,deleted,seq}], seq}`, oldest first, at most 500; `since=0` gives every live document and the kept tombstones |
| `GET /__ah/data/C/ID` | 200 with the document, `ETag: "REV"` |
| `PUT /__ah/data/C/ID` with `If-None-Match: *` | 201 `{id,rev,seq}`; creates the document |
| `PUT /__ah/data/C/ID` with `If-Match: "REV"` | 200 `{id,rev,seq}`; replaces the document |
| `POST /__ah/data/C` | 201 `{id,rev,seq}`; creates a document with an id the server picks |
| `DELETE /__ah/data/C/ID` with `If-Match: "REV"` | 200 `{id,rev,seq}`; leaves a tombstone |

Revs in lists, feeds, and write replies are bare strings. Put them in double quotes for `If-Match`, the same form as the `ETag`. A write is never last-write-wins:

- 409 `{"error":"conflict","current":{id,rev,body}}`: someone wrote the document after you read it, or a create found the id taken. Apply your change to `current.body` and send it with `If-Match: "current.rev"`, or show both versions and let the user choose.
- 410 `{"error":"resync"}` on a poll: the owner cleared data, or tombstones newer than your `seq` were purged. Drop your local copy and load again from `since=0`.
- 404: data is off, the site is public, your access ended, or the document does not exist. The server gives the same answer for all four.
- 413 `too_large`, `data_limit`, or `quota_exceeded`. 428 when a write has neither `If-Match` nor `If-None-Match: *`. 429 with `Retry-After`.

```js
const API = "/__ah/data/notes";

async function call(method, path, body, headers = {}) {
	const h = { "X-AH-Data": "1", ...headers };
	if (body !== undefined) h["Content-Type"] = "application/json";
	const r = await fetch(API + path, { method, headers: h, cache: "no-store", body: body === undefined ? undefined : JSON.stringify(body) });
	const data = await r.json().catch(() => null);
	if (!r.ok) throw Object.assign(new Error(data?.error ?? r.status), { status: r.status, data, retryAfter: r.headers.get("Retry-After") });
	return { data, etag: r.headers.get("ETag") };
}

const { data: list } = await call("GET", "");                 // {items, next_cursor}
await call("PUT", "/n1", { text: "hello" }, { "If-None-Match": "*" }); // create; 409 if n1 exists
const { data: note, etag } = await call("GET", "/n1");         // etag is "REV" with its quotes

try {
	await call("PUT", "/n1", { ...note, text: "edited" }, { "If-Match": etag });
} catch (e) {
	if (e.status !== 409) throw e;
	const cur = e.data.current; // what is stored now: {id, rev, body}
	await call("PUT", "/n1", { ...cur.body, text: "edited" }, { "If-Match": `"${cur.rev}"` });
}

let seq = 0;
for (;;) {
	try {
		const { data: page } = await call("GET", `?since=${seq}`);
		for (const c of page.changes) {
			// c.deleted: drop c.id. Otherwise GET /c.id, unless you already hold c.rev.
		}
		seq = page.seq;
		if (page.changes.length === 500) continue; // more changes waiting
	} catch (e) {
		if (e.status === 410) { seq = 0; continue; } // drop local copies first
		if (e.status === 429) await new Promise(r => setTimeout(r, 1000 * Number(e.retryAfter ?? 1)));
	}
	await new Promise(r => setTimeout(r, 2000));
}
```

`docs/site-data/demo/index.html` is a complete page: a shared transcript where each line is one document. It polls every 2 seconds, keeps a line you are editing out of the poll, and on 409 asks which version to keep. `scripts/data-browser-demo.sh OUT_DIR` publishes it on a local stack and drives it in two Chromium contexts. It needs Docker and Python Playwright.

Scripts and agents use the same document routes with a bearer token at `/v1/sites/SITE_ID/data/C/...`, with no `X-AH-Data` header. Reads need view access. Writes need a writer, and a team reader gets 403.

## Projects and folders

Every site is an artifact inside a project, optionally inside folders. A project belongs to one user or one team. Folders nest at most 5 deep. Each user has a `Default` project. It holds new sites published without `--project`, and you cannot rename or delete it. Upgrading puts every existing site in its owner's `Default` project, with the same id, URL, visibility, and grants.

```bash
ah project create "Reports"                    # prints the project, with its id
ah project create "Shared" --team TEAM_ID      # owned by a team; any member may write
ah folder create PROJECT_ID "Q4" --parent FOLDER_ID   # omit --parent to create at the project top
ah publish --project PROJECT_ID --folder FOLDER_ID ./site
ah move SITE_OR_FOLDER_ID --to PROJECT_OR_FOLDER_ID
ah project list                                # your projects as trees, with tags
ah project rename PROJECT_ID "New name"
ah project delete PROJECT_ID --recursive       # without --recursive, a non-empty project gives 409
```

Republish with `--site` and no `--project` or `--folder` to keep the site where it is. Folders cannot move to another project, and nothing moves to a project with another owner. The project owner user, any member of the owning team, and admin can write. Only the owner user or owning team members can set a password or link.

## Visibility per level

Projects and folders take `public`, `team`, `owner`, or `inherit` (no restriction of their own). Sites take `public`, `team`, or `owner`. A reader must pass the visibility of the site and of every folder and project above it, so a level can narrow access but never widen it. `owner` means the project's owner user, or any member of the owning team.

```bash
ah project create "Private" --visibility owner
curl -X PATCH -H "Authorization: Bearer $ARTIFACT_HOST_TOKEN" \
  -d '{"visibility":"team","team_id":"TEAM_ID"}' $ARTIFACT_HOST_URL/v1/folders/FOLDER_ID
```

A password or link on a site opens that site even when a project or folder above it is restricted. It never opens other sites, folders, or the project. A site is served anonymously on its content host only when every level above it is `public` or `inherit`. A public site under a restricted folder gives 404 to anonymous readers. Changing visibility or moving a site so that a site with a password or link becomes effectively public fails with 400. Remove the grants first.

## Tags

Tag projects, folders, sites, and files of a site's current version. Tags are trimmed and lowercased, 1 to 50 characters, with no `/`. Each node or file takes at most 20.

```bash
ah tag add NODE_ID draft q4
ah tag rm NODE_ID draft
ah tag add SITE_ID --path charts/sales.html chart
```

`ah tag` prints the target's tags after the last change. A file tag stays when you republish. It is hidden while the path is missing from the current version, and it returns with the path.

## Search

`ah search` finds projects, folders, sites, and files by name or file path (case-insensitive substring) and by tags. Multiple `--tag` values must all match.

```bash
ah search report --tag q4 --kind artifact --in PROJECT_ID
```

Results include only items you can read without a grant, in projects that you or your teams own, or shared with one of your teams through `team` visibility. Other users' public sites are not included. Each item has `kind`, `id` (for a file, its site's id), `name`, `path`, `tags`, `file_path` for files, and `url` for sites and files. Site items also have `thumbnail_url` when you can open that site's thumbnail now. Items from `GET /v1/sites` and `ah list` get the same field. The API returns pages of 200 with `next_cursor`, and `ah search` follows every page and prints one JSON array. Each caller runs one search at a time, at most 5 a second after a burst of 10. Past that the server answers 429 with `Retry-After`, and `ah search` waits and retries.

## Quota

A project's owner, user or team, pays for the bytes of every stored version of its sites. A publish that would go over the limit fails with 413 `{"error":"quota_exceeded","usage":N,"limit":N}` and writes nothing to S3.

```bash
ah quota                          # usage and limit for you and your teams; usage null = not yet measured
ah quota set team TEAM_ID 10GiB   # admin token; sizes are bytes or whole KiB, MiB, GiB, TiB
ah quota set user USER_ID default # back to ARTIFACT_HOST_DEFAULT_QUOTA
ah admin backfill-sizes           # admin token; measure sites published before the upgrade now
```

Limits are not enforced until every pre-upgrade version is measured (`enforced` in the output). The reconciler measures them every 10 minutes. Each site keeps `ARTIFACT_HOST_KEEP_VERSIONS` versions (default 5). Old versions are deleted from S3 only when `ARTIFACT_HOST_PRUNE=on`. Keep it `off` until you no longer need to roll back to a DB backup. `/admin` shows a Quotas section where admin can set limits.

## Thumbnails

With `ARTIFACT_HOST_RENDERER_URL` set, `ah` draws a PNG of each new site version in a headless Chromium sidecar. The page can load only its own files and the allowed CDNs. Publish never waits on the renderer.

```bash
ah publish --no-thumbnail ./site      # or --thumbnail; omitted keeps the site's setting
curl -X PATCH -H "Authorization: Bearer $ARTIFACT_HOST_TOKEN" \
  -d '{"thumbnails":"off"}' $ARTIFACT_HOST_URL/v1/projects/PROJECT_ID
curl -H "Authorization: Bearer $ARTIFACT_HOST_TOKEN" -o thumb.png $ARTIFACT_HOST_URL/v1/sites/SITE_ID/thumbnail
```

The `thumbnails` setting is `on`, `off`, or `inherit` on any project, folder, or site. The nearest `on` or `off` wins, and the default is `on`. `off` stops new renders and hides existing thumbnails. The thumbnail endpoint gives 404 when the renderer is off, you cannot read the site, the setting is `off`, or no thumbnail exists yet. While a new version renders, the previous version's thumbnail shows. `/admin` shows thumbnails in the site list.

## Config

| Variable | Meaning |
| --- | --- |
| `ARTIFACT_HOST_DEFAULT_QUOTA` | Limit for owners with none of their own, like `5GiB`. Empty means no limit. |
| `ARTIFACT_HOST_KEEP_VERSIONS` | Versions kept per site, at least 1. Default 5. |
| `ARTIFACT_HOST_PRUNE` | `on` deletes versions past `KEEP_VERSIONS`. Default `off`. |
| `ARTIFACT_HOST_RENDERER_URL` | Chromium DevTools URL of the renderer sidecar, like `http://renderer:9222`. Empty turns thumbnails off. |
| `ARTIFACT_HOST_DATA_SQLITE` | Path of the site data DB. Default `site-data.db` beside the main DB (`--sqlite`). |
| `ARTIFACT_HOST_TRUSTED_PROXIES` | CIDRs or IPs whose `X-Forwarded-For` is read. Empty ignores the header. A bad entry stops `serve` with exit 2. |

## API

| Method | Path | Who |
| --- | --- | --- |
| `POST` | `/v1/users` | admin token, JSON `{"name"}` |
| `POST` | `/v1/teams` | admin |
| `POST` | `/v1/teams/{id}/members` | admin, JSON `{"user_id"}` |
| `POST` | `/v1/sites` | user token, tar body, headers `Visibility`, optional `Site-Id`, `Team-Id`, `Site-Name` (URL query-encoded UTF-8), `Project-Id`, `Folder-Id`, `Thumbnails` (`on` or `off`); 413 over quota |
| `GET` | `/v1/sites` | user token; optional query `name`, `visibility`, `scope` (`all`, `owned`, `team`); items carry `thumbnail_url` when you can open the thumbnail |
| `PATCH` | `/v1/sites/{id}` | writer, JSON with any of `name` (empty clears), `parent_id`, `visibility`, `team_id`, `thumbnails`, `data` (`on` or `off`); 204 |
| `DELETE` | `/v1/sites/{id}` | writer |
| `GET` | `/v1/sites/{id}/thumbnail` | user token that can read the site (grants do not count); PNG, `Cache-Control: private, no-store` |
| `PUT`, `DELETE` | `/v1/sites/{id}/file-tags/{tag}?path=P` | writer; returns `{"tags"}` |
| `POST` | `/v1/projects` | user token, JSON `{"name"}`, optional `owner_team_id`, `visibility`, `team_id` |
| `GET` | `/v1/projects` | user token; project trees you may see, with tags |
| `PATCH` | `/v1/projects/{id}` | writer, JSON with any of `name`, `visibility`, `team_id`, `thumbnails`; 204 |
| `DELETE` | `/v1/projects/{id}` | writer; `?recursive=true` when not empty |
| `POST` | `/v1/projects/{id}/folders` | writer, JSON `{"name"}`, optional `parent_id`, `visibility`, `team_id` |
| `GET` | `/v1/folders/{id}` | user token; folder tree |
| `PATCH` | `/v1/folders/{id}` | writer, JSON with any of `name`, `parent_id`, `visibility`, `team_id`, `thumbnails`; 204 |
| `DELETE` | `/v1/folders/{id}` | writer; `?recursive=true` when not empty |
| `PUT`, `DELETE` | `/v1/nodes/{id}/tags/{tag}` | writer; returns `{"tags"}` |
| `GET` | `/v1/search` | user token; query `q`, `tag` (repeatable), `kind` (`project`, `folder`, `artifact`, `file`), `in`, `cursor`; `{items, next_cursor}` |
| `GET` | `/v1/quota` | user token: you and your teams; admin: every user and team |
| `PUT` | `/v1/quotas/{user\|team}/{id}` | admin, JSON `{"bytes": N}`, `"1GiB"`, or `null` for the default |
| `POST` | `/v1/admin/backfill-sizes` | admin |
| `PUT` | `/v1/sites/{id}/password` | owner, JSON `{"password"}` (8 to 1024 bytes) |
| `DELETE` | `/v1/sites/{id}/password` | owner |
| `POST` | `/v1/sites/{id}/links` | owner, JSON `{"label","expires_in"}`, `expires_in` like `7d` or `12h` (default `7d`); URL returned once |
| `DELETE` | `/v1/sites/{id}/links/{link_id}` | owner |
| `GET` | `/v1/sites/{id}/access` | owner; `has_password`, link metadata, `content_url` |
| `GET` | `/v1/sites/{id}/data` | writer; `data`, `docs`, `bytes`, `collections` |
| `GET` | `/v1/sites/{id}/data/export` | writer; NDJSON of live documents, optional `?collection=` |
| `DELETE` | `/v1/sites/{id}/data` | writer; clears data, optional `?collection=`; returns the status |
| `GET`, `PUT`, `POST`, `DELETE` | `/v1/sites/{id}/data/{c}/...` | user token; the content-host document routes, read needs view access, write needs a writer |
| `GET` | `/s/{id}/...` | ACL on the site; anonymous on a public or granted site gets 302 to the content host |
| `GET` | `https://{id}.u.artifacts.noomz.space/...` | content host: anyone on a public site, password or link session otherwise |
| `GET`, `POST` | `/__ah/login`, `/__ah/link/{token}` | content host only; viewer forms |
| `GET`, `PUT`, `POST`, `DELETE` | `/__ah/data/{c}/...` | content host only; site data, see Site data |
| `GET` | `/admin/thumbs/{id}` | admin session |

"Writer" is the project owner user, a member of the owning team, or admin.

## Deploy

Production on proxy-a is `https://artifacts.noomz.space`, with content hosts under `*.u.artifacts.noomz.space`. Bucket `noomz-artifact-host` in `ap-southeast-1`. Run these from your laptop:

1. `deploy/setup-wildcard-cert.sh` (once, safe to re-run): the IAM user `artifact-host-certbot` may change only the `_acme-challenge.u.artifacts.noomz.space` TXT record. Its key goes in `/root/.aws/credentials` on the host, never in the app's `.env`. The script also issues the `*.u.artifacts.noomz.space` cert through `certbot-dns-route53` (it renews and reloads nginx by itself) and sets the wildcard A record in Route 53.
2. `deploy/bootstrap-proxy-a.sh` (first install) or `deploy/rebuild-proxy-a.sh` (push HEAD first). Both run `deploy/install-proxy-a.sh` on the host. That script stops if the wildcard cert is missing, then installs `nginx-http.conf` for the main host and `nginx-content.conf` for content hosts. It ends by checking `/healthz` and a 404 from an unknown content host.

The first deploy of the hierarchy release pins the compose networks to `172.28.70.0/24` and `172.28.71.0/24`. Before it, check that nginx on proxy-a reaches `ah` from `172.28.70.1`, then run `docker compose down` once (no `-v`) on the host so the new subnets apply. The install script copies `artifact-host.db*` and `site-data.db*` to `/opt/artifact-host/backups/<UTC time>/` before it starts the new container.

`nginx-content.conf` turns off access and error logs for `/__ah/link/`, and turns off logging on the plain-HTTP redirect, since those paths hold link tokens. `go test ./deploy` checks this and that all deploy files name the same content domain.

The agent skill is `skill/SKILL.md`. Copy it into the agent's skills directory.

## Build

```bash
go test ./...
go build -o ah ./cmd/ah
```
