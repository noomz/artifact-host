# Admin UI redesign

Goal: replace the single-table `/admin` page with the approved mockup (`docs/admin-ui/mockup.html`): left nav (Sites, Users & teams, Storage & quotas), summary strip, searchable grid/list of sites, a side panel per site, owner names instead of hex ids, a page-title fallback for unnamed sites, and a "Same content as …" flag on sites whose current files match another site's.

Approved by the user on 2026-12-01 ("Approve all").

## Data shape

Two new columns on `versions` (append a migration in `internal/meta/migrate.go`; never edit an applied one):

| column | type | meaning |
|---|---|---|
| `title` | TEXT NOT NULL DEFAULT '' | text of the first `<title>` in the version's `index.html`, entity-decoded, whitespace-collapsed, at most 200 runes; '' when none |
| `digest` | TEXT NOT NULL DEFAULT '' | hex sha256 over the version's files sorted by path, each fed as `path NUL hex(sha256(content)) LF`; '' means not computed yet |

Both are set at publish, inside the same commit that records the version's inventory. A version published before this change has '' and is filled by the existing backfill (`ah admin backfill-sizes` / `POST /v1/admin/backfill-sizes`), which reads the files from S3.

Admin view model (`internal/httpapi/admin.go`):

- `siteView` gains `Title string` (current version), `OwnerName string`, `Updated time.Time` (current version created_at), `Bytes int64` (current version bytes), `SameAs []domain.SiteID` (other sites whose current version has the same non-empty digest), `Versions` (latest 5: seq, created_at, bytes).
- Duplicates are computed in Go from one query over current versions: group by digest, skip ''.
- `dashData` gains `Stats`: site count by visibility, active (unexpired) link count, total stored bytes, total data bytes, duplicate site count.
- Display name rule, one helper: `Name` if set, else `Title`, else "Untitled"; a fallback (not `Name`) renders italic with the 8-char id prefix.

## UI

`internal/httpapi/templates/dashboard.html` is rewritten to match the mockup. Server-rendered; small inline script for tabs (URL hash), search/filter/sort over `data-*` attributes, grid/list toggle, and the side panel. Each site's panel is server-rendered in a hidden `<template>` so every action stays a CSRF form POST to the existing routes. Delete asks the admin to type the first 8 characters of the site id before the form submits. No new admin routes. Admin CSP stays as is.

## Checklist

1. [ ] Migration: `versions.title`, `versions.digest`
2. [ ] Publish computes and stores title + digest
3. [ ] Backfill fills title + digest for old versions
4. [ ] Meta query for admin site rows (current version title, digest, bytes, created_at, owner name)
5. [ ] View model: display name, SameAs, Stats, Versions
6. [ ] Template rewrite to mockup
7. [ ] Tests: migration, publish, backfill, admin render (fallback title, same-as flag, owner name, all existing actions still post with csrf)
8. [ ] `go test ./...` green; screenshot the real `/admin` against a local server
9. [ ] Review pass, then commits

Throughput checkpoint:
- Blocking first steps: items 1–4 (schema and query) gate 5–6.
- Independent workstreams: n/a, every item writes the admin or publish path; one owner.
- Shared mutable state: `migrate.go` and `admin.go` are single-writer; one owner avoids conflicts.
- Smallest safe decomposition: one owner in its own worktree, because schema, publish, view and template change together.
