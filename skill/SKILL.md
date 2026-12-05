---
name: artifact-host
description: Publish a static HTML site to self-hosted artifact-host. Use when the user wants to share an agent-made page, dashboard, HTML export, or OpenDesign project as a public, owner-only, or team URL, share a private page by password or share link with people who have no account, or build a protected page whose viewers save shared data (transcripts, lists, notes).
---

# Publish to artifact-host

## Done when

The user has a URL. In a browser, a public site's URL opens the page on its own host `https://SITE_ID.u.artifacts.noomz.space/` (the `/s/` URL answers 302 there; use `curl -L`). Owner/team URLs return 401 without the token. Send it as `Authorization: Bearer $ARTIFACT_HOST_TOKEN`, or as the **password** of HTTP Basic: `curl -u anything:$ARTIFACT_HOST_TOKEN URL` (any username). Basic only reads, and no browser prompts for it; publish and every other write need the bearer header.

## Steps

1. Need `ARTIFACT_HOST_URL` and `ARTIFACT_HOST_TOKEN`. If missing, stop and ask. Do not invent a host. For an OpenDesign project, follow [OpenDesign handoff](references/open-design.md) instead of steps 2–4 below, then give the user the result.
2. Put the site in one directory with `index.html` at the top. No backend. Relative asset paths and links only. Pages may load scripts and styles only from their own files, jsDelivr, unpkg, cdnjs, esm.sh, and Google Fonts; no forms, no images or `fetch` from other hosts. Inline anything else.
3. If the session has no HTML yet, write a single-file `index.html` (inline CSS/JS). Do not wait on Claude Design, Codex Sites, or a vendor artifact tool.
4. Publish:

```bash
ah publish --visibility public ./DIR
```

`--visibility owner` for only the token owner. `--visibility team --team TEAM_ID` for a team. `--site SITE_ID` replaces the current version of an existing site and keeps its visibility and team unless you pass `--visibility`.

If `ah` is not on PATH, POST a tar of the directory to `$ARTIFACT_HOST_URL/v1/sites` with `Authorization: Bearer $ARTIFACT_HOST_TOKEN` and header `Visibility`.

5. Give the user the JSON `url` field. Do not paste the token.

## Organize, tag, and find

Use these only when the user asks for a project, folder, tag, or search. Without `--project`, a new site goes to the publisher's `Default` project.

- Projects: `ah project list` prints your project trees with ids. `ah project create "NAME"` makes one; add `--team TEAM_ID` for a team-owned project and `--visibility owner|team|public|inherit` to restrict it.
- Folders: `ah folder create PROJECT_ID "NAME"`, with `--parent FOLDER_ID` to nest (5 levels at most).
- Publish into one: `ah publish --project PROJECT_ID --folder FOLDER_ID ./DIR`. Move later with `ah move SITE_ID --to FOLDER_ID`.
- Visibility narrows at each level. A `public` site in an `owner` folder is not public. Tell the user who can read it.
- Tags: `ah tag add ID TAG...`, `ah tag rm ID TAG...`. For a file of a site, add `--path FILE`. Tags are lowercased, 1 to 50 characters, no `/`, at most 20 per item.
- Search: `ah search [TEXT] [--tag T]... [--kind project|folder|artifact|file] [--in NODE_ID]` prints one JSON array. It finds only items in projects you or your teams own, or shared with your team. It waits out rate limits by itself.
- Thumbnails: `--no-thumbnail` on publish skips the preview. Artifact items in search and `ah list` have `thumbnail_url` when a thumbnail is available to you. Fetch it with the bearer token.
- Quota: `ah quota` prints `usage` and `limit` in bytes for you and your teams. A publish over the limit fails with 413 `quota_exceeded`. Tell the user. Do not delete their sites to make room.

## Share a private page without an account

Only for `owner` or `team` sites, and only the site owner's token can do it. Public sites reject grants. Password and link can be used alone or together.

- Password: `ah password set SITE_ID` prompts. In a non-interactive session, pipe it: `printf %s "$PW" | ah password set SITE_ID --stdin`. Use the password the user gave. Never pass it as a flag, and do not echo it back. 8 to 1024 bytes.
- Link: `ah link create SITE_ID --label "who it is for" --expires 7d` (default 7d, max 365d). The URL is printed once, so give it to the user right away. It is a secret: anyone with it can read the site until it expires or is revoked.
- Check state: `ah access SITE_ID` prints `has_password`, link ids and expiry, and `content_url`. Give viewers `content_url` or the link URL. The `/s/` URL also redirects there, but `content_url` skips the hop.
- Undo: `ah password clear SITE_ID`, `ah link revoke SITE_ID LINK_ID`. Takes effect on the next request.

- Give an agent or script one site only: hand it the site password or a link token (the last part of the link URL), not an account token. It reads with `curl -K FILE https://SITE_ID.u.artifacts.noomz.space/PATH`, where FILE (`chmod 600`) holds `user = "x:SECRET"` (quoted, so a password with spaces works; write a `"` in it as `\"` and a `\` as `\\`). That keeps the secret off the command line and out of shell history; `curl -u x:SECRET` works too but exposes it there. Never run curl with `--trace` on these requests: the trace records the header. The username is ignored. It reads pages and assets of that site only. A Basic request never writes and never reads site data, but the secret is still a full viewer secret: through the form or link page it opens a normal session, which can read and write the site's shared data when data is on. Hand it out only to someone you would let do that. 401 = wrong secret; 429 = too many wrong passwords, wait. A redirect to `/__ah/login` means no Basic was sent.

If the server says passwords and share links need `ARTIFACT_HOST_CONTENT_DOMAIN`, the feature is off on that host. Tell the user. Do not fall back to making the site public.

## Pages that save shared data

Use this when viewers of a protected page should save something together, like a shared transcript, list, or notes. The page has no other backend, and its CSP keeps `fetch` and XHR on the site's own host.

1. The site must be `owner` or `team` with a password or link, never public. A public site never serves data.
2. Turn data on: `ah publish --visibility owner --data on ./DIR`, or `ah data on SITE_ID` for an existing site.
3. In the page, call `/__ah/data/COLLECTION` on its own host with header `X-AH-Data: 1`, and `Content-Type: application/json` on writes. Collection names are `a-z 0-9 _ -`. Document ids are `A-Z a-z 0-9 . _ -`. Each document is JSON of at most 1 MiB.

```js
const call = async (method, path, body, headers = {}) => {
	const h = { "X-AH-Data": "1", ...headers };
	if (body !== undefined) h["Content-Type"] = "application/json";
	const r = await fetch("/__ah/data/notes" + path, { method, headers: h, cache: "no-store", body: body === undefined ? undefined : JSON.stringify(body) });
	const data = await r.json().catch(() => null);
	if (!r.ok) throw Object.assign(new Error(data?.error ?? r.status), { status: r.status, data });
	return { data, etag: r.headers.get("ETag") };
};
await call("PUT", "/n1", { text: "hi" }, { "If-None-Match": "*" });  // create
const { data, etag } = await call("GET", "/n1");
await call("PUT", "/n1", { ...data, text: "edited" }, { "If-Match": etag }); // replace if unchanged
const { data: feed } = await call("GET", "?since=0");                 // {changes:[{id,rev,deleted,seq}], seq}
```

4. Poll `?since=SEQ` every 2 seconds with the last `seq`, and fetch each changed id whose rev you do not hold. Revs in feeds and write replies are bare. Quote them for `If-Match`.
5. Handle the answers. 409 has `current: {id, rev, body}`. Apply the user's change to `current.body` and retry with `If-Match: "current.rev"`, or show both versions. Do not overwrite blindly. 410 means drop local state and load again from `since=0`. 404 means data is off or access ended, so show an error. 429 means wait `Retry-After` seconds.
6. Do not overwrite a field the user is editing when a poll brings a newer version. Keep the user's text and let the save get the 409.

The repo's `docs/site-data/demo/index.html` is a complete example. Bytes count toward the owner's quota, and 413 `quota_exceeded` means the owner is out of space. Tell the user. `ah data status SITE_ID` shows usage, `ah data export SITE_ID` saves the documents, and `ah data clear SITE_ID` deletes them. Clear only when the user asks.

## Do not

- Do not upload `.git` or secrets.
- Do not claim the page is private if visibility is `public`. Do not claim it is public if a project or folder above it is restricted.
- Do not make a site `public` to share it with someone who lacks an account. Use a password or link.
- Do not make a site `public` to use site data. Data works only on protected sites.
- Do not use the vendor artifact share button as a substitute when the user asked for artifact-host.
