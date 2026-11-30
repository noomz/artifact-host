---
name: artifact-host
description: Publish a static HTML site to self-hosted artifact-host. Use when the user wants to share an agent-made page, dashboard, HTML export, or OpenDesign project as a public, owner-only, or team URL, or share a private page by password or share link with people who have no account.
---

# Publish to artifact-host

## Done when

The user has a URL. In a browser, a public site's URL opens the page on its own host `https://SITE_ID.u.artifacts.noomz.space/` (the `/s/` URL answers 302 there; use `curl -L`). Owner/team URLs return 401 without a bearer token.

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

If the server says passwords and share links need `ARTIFACT_HOST_CONTENT_DOMAIN`, the feature is off on that host. Tell the user. Do not fall back to making the site public.

## Do not

- Do not upload `.git` or secrets.
- Do not claim the page is private if visibility is `public`. Do not claim it is public if a project or folder above it is restricted.
- Do not make a site `public` to share it with someone who lacks an account. Use a password or link.
- Do not use the vendor artifact share button as a substitute when the user asked for artifact-host.
