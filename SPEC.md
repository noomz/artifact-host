# Artifact discovery and OpenDesign

## §G

Let users name, find, and filter their artifacts.

## §C

- Keep existing artifacts, URLs, ownership, visibility, and publish flows working.
- Private artifacts remain behind HTTP authorization. S3 bucket stays private.
- Do not expose another user's private artifact metadata through listing or filtering.
- OpenDesign research uses primary sources. Separate open-source license, hosting costs, and model/API costs.
- OpenDesign integration is out of scope; track it as a separate effort.
- Questions marked `?` need user confirmation before implementation.

## §I

- `I.publish`: `ah publish` and `POST /v1/sites` accept artifact name.
- `I.list`: authenticated user lists and filters artifacts through CLI and HTTP API.
- `I.rename`: `ah rename SITE_ID NEW_NAME` and authenticated HTTP API rename or clear an artifact name.
- `I.admin`: admin site list displays artifact name.
- `I.research`: document OpenDesign license, costs, integration paths, and security considerations with source links.

## §V

- V1: Artifact name is display metadata, not identity. Existing site IDs and URLs stay unchanged.
- V2: Existing artifacts without names remain readable, listable, and republishable after schema migration.
- V3: Listing requires authentication and returns artifacts owned by requesting user plus team-visible artifacts shared with teams they belong to. Other users' public artifacts are excluded. Return each artifact once.
- V4: Filters include case-insensitive partial name search, visibility (`public`, `owner`, `team`), and scope (`owned`, `team`, both). Filters apply only within authorized results. Empty result is a valid empty list.
- V5: Names are optional and may repeat. Only the owner can rename or clear a name. Empty name clears it. Rename neither republishes nor changes URL. Publishing an existing artifact without specifying a name preserves its name.
- V6: Existing clients may publish without a name. Trim leading and trailing whitespace. Allow Unicode and duplicate names, up to 200 Unicode characters after trimming. Empty or whitespace-only means unnamed.
- V7: OpenDesign evaluation cites primary sources and states unverified assumptions. Do not equate Apache license with zero model, infrastructure, or third-party costs.
- V8: Tests cover migration, owner isolation, filter behavior, naming, and backwards-compatible republish.
- V9: HTTP Basic = bearer token in another header, reads only (`GET`/`HEAD`). Password field = token, username ignored. Never writes, never `/admin`. Server never sends `WWW-Authenticate`. On a content host the Basic password may also be that site's link token or password (V12).
- V10: Valid Basic reads exactly like bearer, incl. staying on `/s/`; bad or empty Basic behaves like bad or empty bearer. Basic password trimmed like bearer token. Every `/s/` answer to a token that resolves to an account, errors included, sends `Cache-Control: no-store`.
- V11: retired 2026-12-05. Trusted-proxy scheme rule reverted: cookie `Secure`/`__Host-` + CSRF origin read `X-Forwarded-Proto` as before 9779040 (any `https` claim only tightens).
- V12: GET/HEAD on content host whose Basic password = live link token of that site (trimmed) or its password (exact bytes) reads that site like a grant session. Pages only: ⊥ data, ⊥ `/s/`, ⊥ `/v1`, ⊥ writes. No session stored, no challenge. Wrong secret = 401.
- V13: Each argon2 check = attempt in form limit (5/IP/site, 100/site); check that ran no argon2 refunded. Parallel requests with same secret share one check + its verdict, not each other's errors. Client at its limit gets no cache hit and joins no running check, decided atomically with the limit. A release takes back exactly its own reservation.
- V14: Verified passwords cached in memory by HMAC(site, PasswordID, client IP, password): an entry answers only the client that verified it. ≤1024 entries, ≤10 min. Password change/clear ends access on next request; a change during the argon2 check opens nothing.
- V15: Account token tried first; recognized account answers exactly as bearer. Live grant cookie needs no password check.

## §T

| id | status | task | cites |
|---|---|---|---|
| T1 | x | Specify name validation and test boundary cases | V5,V6,I.publish,I.rename |
| T1a | x | Specify authenticated rename API and CLI; test owner-only rename and clearing | V1,V5,V8,I.rename |
| T2 | x | Research OpenDesign license, export formats, self-hosting, costs, and safe integration options; record recommendation in `docs/research/open-design.md` | V7,I.research |
| T2a | x | Keep OpenDesign integration out of this spec as a separate effort | V7,I.research |
| T3 | x | Design and test backwards-compatible site metadata migration and name persistence | V1,V2,V5,V6,V8 |
| T4 | x | Add authenticated owned-and-team list API and filters with isolation tests | V3,V4,V8,I.list |
| T5 | x | Add CLI naming and listing, admin display, and user documentation | V1,V4,V5,V6,V8,I.publish,I.list,I.admin |
| T6 | x | Run full Go tests and exercise publish, list, filters, and republish against real service | V2,V3,V4,V5,V8 |
| T7 | x | Basic read auth (bearer in another header, no challenge), `/admin` refuses Basic; `internal/httpapi/basicauth_test.go` + `scripts/basic-live.sh` | V9,V10 |
| T8 | x | Site password + link token over Basic on content host; `internal/httpapi/grant_basic.go` + `grant_basic_test.go` + `scripts/basic-live.sh` | V12,V13,V14,V15 |

## §B

| id | date | cause | fix |
|---|---|---|---|
| B1 | 2026-12-04 | CORP same-origin on token reads blocked sandboxed `/s/` page own CSS/JS (opaque origin) | browser Basic dropped: no challenge, no CORP; V9 |
| B2 | 2026-12-04 | stale Basic read as anonymous still got no-store+CORP (keyed on credential sent, not resolved) | stale-degrade removed, no-store keyed on resolved actor; V10 |
