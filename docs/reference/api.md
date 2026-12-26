# JSON API

The web UI is a client of this API; your own scripts can use it too, with an
[API key](#api-keys). All responses are JSON unless noted. Errors look like
`{"error": "message"}`. The examples use `http://localhost:8080`; put your
instance's address there.

Times in answers are RFC 3339 in UTC (`Z`), within the years 1 to 9999: an
earlier time, such as a wrong date in a message, is given as
`0001-01-01T00:00:00Z`, a later one as `9999-12-31T23:59:59Z`. Sorting and
searching use the exact time. Times inside the `details` of an audit entry
are given as they were recorded.

The [OpenAPI description](./openapi.md) lists every endpoint with its
parameters and answers. A running server serves it as `/api/openapi.json`,
without a login.

## API versions

The API has a version, `1` today: `info.version` of the OpenAPI description.

| Endpoint | Description |
|---|---|
| `GET /api/version` | No login needed. `{"version": "1", "supported": ["1"]}`: the server's API version and every version it serves, oldest first. It names no build or release version. A server older than this endpoint answers `401` without a login (`404` with one): a client reads any answer other than `200` with this body as "server too old". |

Within a version, changes are additive only:

- new endpoints;
- new optional request fields;
- new response fields;
- new values in fields documented as open lists, such as states, reasons
  and audit actions.

Clients ignore fields and values they do not know. Every other change makes
a new version: removing or renaming an endpoint or a field, changing a
type or a meaning, a new required request field. A new version is served
under `/api/v2/…`, next to the unprefixed version 1.

The server keeps the previous version for **at least 12 months after the
first release that offers the new one**. The release notes announce the end
of a version at least one release before the release that removes it.
Security fixes may tighten behaviour within a version.

## Authentication

Every endpoint below needs a session cookie or an [API key](#api-keys) and
answers `401` without one. All of them only see the logged-in user's
accounts and the messages found in them; other users' accounts and messages
answer `404`.

### Sessions

| Endpoint | Description |
|---|---|
| `GET /api/session` | The logged-in user: `{"user": {"name": "admin", "admin": true, "language": "auto", "locale": "auto"}}`. Without a session `401` with `{"error": "login required", "setupRequired": false}`; `setupRequired` is `true` while no user exists, `passkeyOrigin` says where passkeys work (missing when they are off). |
| `POST /api/session` | Log in with `{"username": "...", "password": "..."}`. Answers like `GET` and sets the cookie. For a user with 2FA it answers `200 {"twoFactorRequired": true, "challenge": "..."}` instead and sets no cookie; the challenge is valid for 5 minutes and once. `401` for a wrong name or password, `403` for a locked user and for an [auditor](#auditors) without an active grant (`"you have no active auditor access"`, only after a correct password and second factor), `429` with `Retry-After` (and `retryAfter` in seconds) after too many failures, and after waiting 60 seconds for parallel attempts ahead of it. |
| `POST /api/session/2fa` | Second step for users with 2FA: `{"challenge": "...", "code": "..."}`. `code` is a TOTP code or a recovery code. Answers like `GET` and sets the cookie. `401` for a wrong code or an expired challenge. A challenge accepts at most 3 codes: the wrong code that uses the last one, and every request after it, answer `401` with `too many wrong codes; the login has expired, log in again`, and the login starts again with the password. `429` like the password step. |
| `POST /api/session/passkey/begin` | Start a passkey login: `{"token", "publicKey"}`, where `publicKey` holds the options for `navigator.credentials.get()` (binary values in base64url). `503` without `ARCHIVUM_PUBLIC_URL`, `429` with `Retry-After` (and `retryAfter` in seconds) after 30 starts per minute from one address (IPv6: one `/64`), after 50 starts within 5 minutes from one address (IPv6: one `/64`) or 200 from one IPv6 `/48`, and after 50,000 starts within 5 minutes in total. For the limits within 5 minutes, `Retry-After` is the exact time until the oldest start that blocks this one is 5 minutes old. |
| `POST /api/session/passkey/finish` | `{"token": "...", "credential": {...}}` with the browser's answer in JSON. Answers like `POST /api/session` and sets the cookie. `401` for a passkey that is not accepted or an expired token; for an unknown passkey also `"unknownCredential": true` with `credentialId` and `rpId`. `403` for a locked user. |
| `DELETE /api/session` | Log out (`204`). |

With curl, keep the cookie in a file:

```sh
curl -c cookies.txt -X POST http://localhost:8080/api/session \
  -H 'Content-Type: application/json' -H 'Origin: http://localhost:8080' \
  -d '{"username": "admin", "password": "…"}'
curl -b cookies.txt http://localhost:8080/api/status
```

### API keys

Scripts use an API key instead of a session. Admins and users with 2FA or
passkeys can use the API this way too: the second factor is checked when
the key is created, not on every request. A user creates keys in the web
UI's profile (or with `POST /api/profile/api-keys`), with the password and,
with 2FA on, a code. The key is shown once; the server keeps only its
SHA-256 and the last 4 characters.

A key looks like `ma_` followed by 52 characters from `a-z` and `2-7`. Send
it as `Authorization: Bearer ma_…`:

```sh
KEY=ma_…
# read: search, then download a message
curl -H "Authorization: Bearer $KEY" 'http://localhost:8080/api/messages?q=invoice'
curl -H "Authorization: Bearer $KEY" -o mail.eml http://localhost:8080/api/messages/SHA256/raw
# sync: start a sync of all own accounts
curl -X POST -H "Authorization: Bearer $KEY" http://localhost:8080/api/sync
```

A key has one or more of `read`, `sync` and `annotate`, or, for admins, `metrics` alone:

| Scope | Endpoints |
|---|---|
| `read` | `GET /api/status`, `GET /api/accounts`, `GET /api/messages` (list and search) and every `GET /api/messages/{id}…` endpoint |
| `sync` | `POST /api/sync`, `POST /api/accounts/{name}/sync` |
| `annotate` | `GET /api/annotations`, `POST /api/annotations`: the owner's own [tags and notes](#tags-and-notes) |
| `metrics` | `GET /api/metrics` only. Only an admin creates it (`403` for anyone else), and it is the key's only scope (`400` with another). It works while its owner is an admin: a demoted owner's key gets `403`. |

`sync` does not include `read`: a cron job that only starts syncs needs no
access to mail. Everything else (logins, the profile, users, adding and
changing accounts, listing server folders) is for sessions only. Apart from
tags and notes, a key does no more than its owner could in the web UI: an
admin's key reaches only the admin's own accounts and those shared with them,
like a session.

| Case | Status |
|---|---|
| Unknown, malformed, revoked or expired key, or its owner is locked or removed | `401` `{"error": "invalid API key"}` with `WWW-Authenticate: Bearer … error="invalid_token"` |
| Endpoint outside the key's scopes | `403` `{"error": "this API key lacks the sync scope", "scope": "sync"}` |
| Endpoint for sessions only | `403` `{"error": "not available with an API key"}` |
| The owner must change their password or set up 2FA | `403` with `passwordChangeRequired` or `twoFactorSetupRequired`, as for a session |
| More than 600 requests per key and minute, more than 30 invalid keys per client address (IPv6: per `/64`) and minute, or a wait of 60 seconds for the key checks in flight from that address | `429` with `Retry-After` |

A request with `Authorization: Bearer ma_…` never uses the session cookie,
also when the key is invalid. Other `Authorization` headers, such as Basic
from a reverse proxy, are ignored, and the cookie counts as usual.

Locking a user suspends their keys; unlocking makes them work again. An
admin's password reset revokes them unless asked not to; the user's own
password change and an admin's 2FA reset keep them (after a 2FA reset they
answer `403` until 2FA is set up again). Removing a user deletes their keys.
Revoked and expired keys stay listed for 30 days.

### Devices (native clients)

Native apps (archivum for Mac, later Windows) sign in as a device: the user
confirms the sign-in in the browser, and the app gets its own tokens. The
flow is the authorization code grant with PKCE for native apps (RFC 8252,
RFC 7636). The password is never typed into the app. See
[Device sign-in](./security.md#device-sign-in) for what protects it.

**1. The app opens the confirm page** in the system browser, at
`/device/authorize` (the web UI's confirm page, which arrives with the
web part of device sign-in) with these query parameters, after it started a
listener on a loopback port:

| Parameter | Rule (else `400`, the error names the parameter) |
|---|---|
| `client_id` | `archivum-mac` or `archivum-windows`. |
| `redirect_uri` | Exactly `http://127.0.0.1:PORT/callback` or `http://[::1]:PORT/callback`, `PORT` 1–65535 without a leading zero. Nothing else: no `localhost`, no other path, query or fragment, no other spelling of the address. The port may change from one sign-in to the next. |
| `code_challenge_method` | `S256`. |
| `code_challenge` | `BASE64URL(SHA-256(code_verifier))`, 43 characters. |
| `scope` | Space-separated, each of `read`, `sync` and `annotate` at most once. `annotate` opens the user's own [tags and notes](#tags-and-notes). `metrics` is never a device scope. |
| `state` | 1–512 printable ASCII characters (no space); comes back unchanged. |
| `device_name` | 1–64 characters after trimming, without control or format characters; shown on the confirm page and in the audit log. |

The page shows an 8-digit matching code that the app shows too, so the user
can check that the page belongs to the sign-in they started. The app
computes it from the challenge: the first 4 bytes of
`SHA-256("archivum-device-match:" + code_challenge)` as a big-endian
unsigned integer, modulo 100 000 000, with leading zeros, shown as
`1234 5678`. For the challenge `E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM`
it is `3702 4347`.

The web UI checks the request with `POST /api/device/authorize/preview`
(session; the parameters as JSON) and confirms it with
`POST /api/device/authorize`: the parameters, plus `currentPassword` and,
with 2FA on, `code`, or `passkey` with the result of a passkey confirmation
started with `POST /api/device/authorize/passkey`. The page also sends
`"offlineCopy": true` when it told the user that the device may keep an
[offline copy](#offline-copies); the app cannot ask for it. The confirm
stores a code
for 60 seconds and answers `{"redirect": "http://127.0.0.1:PORT/callback?code=…&state=…"}`,
where the browser goes next. A wrong password or code counts like a failed
login (`401`); `409` when the user has 20 active devices, or with
`code: credentials_changed` when their password, 2FA or passkeys were
changed meanwhile; `429` with 5
confirmed sign-ins of the user (1000 in total) still waiting for their app
(`code: device_signins_open`, which the login limits' `429` does not carry).
Auditors cannot sign in devices (`403`).

**2. The app exchanges the code** at the token endpoint, after it compared
the `state`:

```sh
curl -X POST http://localhost:8080/api/device/token \
  -d grant_type=authorization_code -d code=CODE -d client_id=archivum-mac \
  -d redirect_uri=http://127.0.0.1:PORT/callback -d code_verifier=VERIFIER
```

```json
{"access_token": "mda_…", "token_type": "Bearer", "expires_in": 900,
 "refresh_token": "mdr_…", "scope": "read sync", "device_id": 7,
 "user": {"id": 3, "name": "anna"}}
```

The code works once: a failed try (wrong verifier, redirect or client) uses
it up, and a second use after a successful one signs out the device it
created.

**3. The app uses the access token** like an API key:
`Authorization: Bearer mda_…` (the `mda_` prefix and 52 characters of
`a-z2-7`). It reaches the endpoints of its scopes, as in the table of
[API keys](#api-keys) (`read`, `sync`, `annotate`), and those of the
[offline copy](#offline-copies); every other endpoint answers `403`
`{"error": "not available with a device token"}`, also for an admin's
device. The cases and statuses are those of a key: `401` with
`WWW-Authenticate: Bearer … error="invalid_token"` for a token that is
unknown, revoked, expired or whose owner is locked (`{"error": "the device
token has expired"}` for an expired one), `403` with `scope` for a missing
scope, `403` with `passwordChangeRequired` or `twoFactorSetupRequired`,
`429` for more than 600 requests per device and minute. A refresh token
sent as a bearer token answers `401`. Requests are recorded in the audit log
as for a key, with actor `device` and the device named; what is recorded of
an offline copy is [below](#offline-copies).

**4. The app refreshes** before the access token expires:

```sh
curl -X POST http://localhost:8080/api/device/token \
  -d grant_type=refresh_token -d refresh_token=mdr_… -d client_id=archivum-mac
```

The answer has a new access token and a new refresh token; both old ones
stop. A refresh token lives 60 days and each refresh gives a new one, so a
device ends after 60 days without use. A refresh token that was already
replaced is accepted again while neither token of the new pair has been
used: a client whose answer got lost sends the same token again. In every
other case it signs the device out (`invalid_grant`): either the app or a
thief has a copy. So a client must:

- serialize its refreshes, and store the new refresh token before it uses
  the new access token;
- refresh when less than a minute of the access token is left, by
  `expires_in`, not on a fixed timer;
- on a `401`, refresh once and retry once;
- on `invalid_grant`, act by `code` (below) and ask the user to sign in
  again, never retry in a loop: every refused code or refresh token, also one that worked
  before, counts in the per-address limit shared with API keys (30 per
  minute) and is recorded.

At most 10 refreshes per device and minute (`429`). `scope` cannot be sent
with a refresh.

**Why a refresh was refused.** `invalid_grant` on a refresh has a `code`
that says why the sign-in ended, and with it what happens to the
[offline copy](#offline-copies). For a signed-out device it is the same
whichever of its refresh tokens the app sends:

| `code` | Why | The app |
|---|---|---|
| `device_revoked` | The user or an admin revoked the device, or the app signed out | Deletes the copy |
| `credentials_reset` | An admin or the command line reset the password or 2FA, or removed the passkeys | Deletes the copy |
| `user_removed` | The user was removed | Deletes the copy |
| `credentials_changed` | The user changed their password, removed a passkey or turned off 2FA | Locks the copy until the next sign-in |
| `token_reused` | A replaced refresh token or a sign-in code was used again | Locks the copy until the next sign-in |
| `user_locked` | The user is locked; the refresh token works again after the unlock | Locks the copy and tries again later |
| `expired` | 60 days without use | Locks the copy until the next sign-in |
| `unknown` | The archive does not know the token, for example after a restore from a backup | Locks the copy until the next sign-in |

The list can grow, and `code` can be missing: then the app locks the copy
until the next sign-in. A device that was signed out for a reason that locks
answers `device_revoked` or `credentials_reset` once the user, an admin or
the app does something that deletes, so an app with a locked copy asks again
from time to time. A refused code exchange has no `code`.

**Rules of the token endpoint** (`POST /api/device/token`) and of
revocation (`POST /api/device/revoke`): the body is a form
(`application/x-www-form-urlencoded`, else `415`) of at most 4 KiB, with no
parameter twice and nothing in the query string (`invalid_request`). A
request with an `Origin` header answers `403`: browsers always send one, so
a web page cannot use these endpoints. They read no cookie and set none,
and their answers carry `Cache-Control: no-store`. A bearer token on them
answers `403`. Errors follow RFC 6749:

| Case | Answer |
|---|---|
| Missing or malformed parameter, a parameter in the URL or twice, `scope` on a refresh | `400` `{"error": "invalid_request", "error_description": "…"}` |
| Unknown, expired, used or cancelled code; wrong verifier, redirect or client; unknown, expired, replaced or revoked refresh token; the user is locked; 20 devices | `400` `{"error": "invalid_grant", …}` |
| Another `grant_type` | `400` `{"error": "unsupported_grant_type", …}` |
| The user must change their password or set up 2FA | `403` with `passwordChangeRequired` or `twoFactorSetupRequired`; the refresh token stays valid |
| Too many refused tokens or codes from the address (every `invalid_grant` except the device limit, and every sign-out that revoked nothing), too many refreshes | `429` with `Retry-After` |

**Sign-out**: `POST /api/device/revoke` with `token` (the current access
token or the refresh token) and `client_id` signs the device out (RFC 7009).
For a device that is signed out with `copyLocked`, it ends that state. It
answers `200` also for an unknown token or another client's, and then
revokes nothing; such a token counts in the per-address limit (`429` after
30 a minute). On "Sign out" a client stops using its tokens at once,
whatever the answer: it drops the access token and keeps the refresh token
only for the sign-out. When the sign-out answers `429` (or does not reach
the server), the device stays active on the server: the client sends the
sign-out again later, after `Retry-After`, with that refresh token, uses it
for nothing else, and drops it once the sign-out answered `200`. The user
can also sign the device out in the profile.

**Devices in the profile and for admins** (session only; an API key or a
device token gets `403`, and so does an auditor's session):

| Endpoint | Description |
|---|---|
| `GET /api/profile/devices` | Own devices, newest first, also expired and revoked ones for 30 days after their end, and those with `copyLocked` or `copyDeletionRequested` until the refresh token expires, if that is later: `{"max", "devices": [{"id", "name", "client", "scopes", "createdAt", "lastUsedAt", "lastFeedAt", "expiresAt", "revokedAt", "state", "copyLocked", "copyDeletionRequested"}]}`. `max` is the number of active devices a user can have (20), `lastFeedAt` the last successful check of the [offline copy](#offline-copies) (`null`: never), `expiresAt` when the refresh token expires (each refresh moves it 60 days on), `state` is `active`, `expired` or `revoked`. `copyLocked`: the device is signed out, its offline copy is locked, and its deletion can still be requested. `copyDeletionRequested`: the device was signed out so that the app deletes its offline copy at its next connection; whether it did is not known. Never a token. |
| `DELETE /api/profile/devices/{id}` | Sign out an own device (`204`); its tokens stop at once. No password needed. For a signed-out device with `copyLocked` it requests that the app deletes the copy (`204`). Another user's device, an unknown one and any other revoked one answer `404`. |
| `GET /api/users/{name}/devices` | Admins only (`403` for anyone else, before any lookup, and for the own user, who uses the profile): the user's devices like `GET /api/profile/devices`, without `max`. `404` for an unknown user. |
| `DELETE /api/users/{name}/devices/{id}` | Admins only: sign out one of the user's devices, or request the deletion of its locked copy, like `DELETE /api/profile/devices/{id}` (`204`); `404` for a device of another user. |
| `DELETE /api/users/{name}/devices` | Admins only: sign out all of the user's devices and cancel the sign-ins confirmed in the browser but not yet completed by the app, as a password reset does; locked offline copies of devices signed out before are to be deleted too. Answers `200 {"revoked": n}`, without those; the entry is written also when there was nothing to sign out (`devices_revoked` 0). |

Each sign-out is recorded as `device.revoke`, and each request to delete a
locked copy as `device.copy_delete`, with reason `user` or `admin`; see [Audit log](../guide/audit-log.md).

Locking a user suspends their devices: they get `401` and `invalid_grant`
until the user is unlocked, and then work again. An admin's password reset
(also with `revokeApiKeys: false` or `--keep-api-keys`), the user's own
password change, removing a passkey, an admin's 2FA reset and turning off
one's own 2FA sign out all of the user's devices, and cancel sign-ins
confirmed but not yet exchanged. Removing a user deletes their devices;
until they expire, their refresh tokens answer `invalid_grant` with `code:
user_removed`.

### Offline copies

A device can keep a copy of its user's own accounts. See
[Offline copies](./security.md#offline-copies) for what that means for the
mail. The `GET` endpoints tell it what to copy and what changed, without
mail content; the two `POST` endpoints give it the mail. Only a device token opens them, with the scope `read` and a
sign-in confirmed with the offline copy:

| Case | Status |
|---|---|
| A session, an auditor's too, or an API key | `403` |
| A device without the scope `read` | `403` with `scope` |
| A device whose sign-in was confirmed without the offline copy, such as every one from before version 1.16.0 | `403` with `code: offline_not_confirmed`; everything else works as before. The user signs the device in again |
| The cursor or `after` value cannot be continued | `410` with `code: resync_required` |
| No turn for a bulk fetch: the user has one running, or too many wait | `429` with `Retry-After` |

| Endpoint | Description |
|---|---|
| `GET /api/offline/accounts` | The user's own accounts, removed ones included: `{"accounts": [{"id", "name", "kind", "removed", "offline", "reason", "folders": [{"id", "name", "delimiter", "uidValidity"}]}]}`. Never an account shared with the user or read through access by address. An account that must not be copied has `"offline": false`, a `reason` (`group_setting`: its customer group rules out offline copies of encrypted accounts; an open list) and no folders; it can still be read online. |
| `GET /api/offline/changes` | What changed since `cursor`: `{"cursor", "more", "leaseDays", "accounts": [{"id", "tag"}], "changes": […]}`. Without `cursor`, a first cursor and no changes. `accounts` are all accounts to copy, on every page; `tag` changes with anything `GET /api/offline/accounts` says about the account. A change is a location as below in its present state, or `{"id", "removed": true}`; a page has each location once. `more`: ask again at once; a page can be empty and still have `more`. After `leaseDays` days without a successful check the app locks its copy. |
| `GET /api/offline/accounts/{id}/locations` | The walk over an account's locations, up to 1,000 a page: `{"locations": [{"id", "account", "folder", "sha256", "size", "uidValidity", "uid", "flags", "internalDate", "sentAt", "sortAt", "goneAt", "text", "envelope"}], "after"}`. `after` is the query parameter for the next page, `null` on the last. `404` for every account that is not to be copied, also an unknown one. |
| `POST /api/offline/content` | Texts and envelopes of up to 200 locations: `{"text": [id, …], "envelopes": [id, …], "maxBytes"}`. The answer is NDJSON, up to 2 MiB, see [Bulk fetch](#bulk-fetch). |
| `POST /api/offline/raw` | The original files of up to 100 messages: `{"sha256": ["…"], "maxBytes"}`. The answer is `multipart/mixed`, up to 32 MiB, see [Bulk fetch](#bulk-fetch). |

`text` names the text a location shows and `envelope` its SMTP envelope
(`null` without one): when one of them changes, the text or the envelope the
device holds is out of date. `annotation` is there for a device with the
scope `annotate`: an opaque value that changes with the user's tags or note
on the message, `null` without any. A location whose `uidValidity` is not its
folder's is from before the mail server renumbered the folder. `cursor`,
`after`, `tag`, `text` and `envelope` are opaque.

A client:

- takes a first cursor, then walks each account, then follows the feed from
  that cursor: what changes during the walk is in the feed;
- reads the accounts again when a tag or the set of accounts changes, walks
  an account that is new, and drops all locations of one that is no longer
  listed: they get no removal of their own;
- drops a message with its last location, stores the cursor together with
  the changes it applied, and sends one request at a time;
- on `410`, takes a new cursor and walks every account again, and keeps the
  files that are still named by their SHA-256. It carries no `id` over: after
  a restore of the server they can name something else;
- drops its envelopes as well on `410` and at a new sign-in, and shows
  nothing of an old copy before the walk has ended.

A change shows up once every transaction that was open when it was made has
ended, so during a long one it can take a while; none is skipped.

The first page of a walk is recorded as `device.sync_start` before it is
sent, and each bulk fetch as `device.sync_batch` (`503` without the entry,
as everywhere). The list of accounts, the further pages and the checks for
changes are not recorded; `lastFeedAt` in the device lists shows the last check.

#### Bulk fetch

`POST /api/offline/content` answers with one JSON object per line, in the
order asked, texts first:

| `type` | Fields |
|---|---|
| `text` | `location`, `sha256`, `tag` (the location's `text`), `size`, `messageId`, `inReplyTo`, `references`, `thread`, `subject`, `from`, `to`, `cc`, `sentAt`, `sortAt`, `attachmentNames`, `hasAttachment`, `body`, `indexVersion`, `attachments`: `[{"part", "filename", "status", "text"}]` |
| `envelope` | `location`, `sha256`, `value` (the location's `envelope`), `mailFrom`, `rcptTo`, `receivedAt`, `clientIp`, `helo` |
| `end` | The last line: `overLimit` and `notAvailable`, each `{"text": [id, …], "envelopes": [id, …]}` |

`thread` is the same for all messages of a conversation. It is the plain
value also for a message of an encrypted account, where the other endpoints
use a key instead. `attachments` is empty where the location does not show
the text of its attachments. For an attachment with status `truncated` the
end of the text can differ between two copies of a message with one `tag`.

`POST /api/offline/raw` answers with one `message/rfc822` part per message,
in the order asked, with `Content-Length` and the file name
`<sha256>.eml`. The last part is `application/json`: `overLimit`, `tooLarge`
and `notAvailable`, each a list of SHA-256 values.

- `overLimit`: did not fit any more; ask again. The content answer always
  has at least one record.
- `tooLarge`: larger than the answer may be. Get it with
  `GET /api/messages/{id}/raw`, which can be continued with `Range`.
- `notAvailable`: not in an account to copy, deleted meanwhile, never there,
  or, for a file, there but not readable on the server (its log says so); they
  are not told apart.

`maxBytes` lowers the limit of an answer, for a slow line; a larger value
than the limit counts as the limit.

A client asks for one location of each pair of `sha256` and `text` it has no
text for, and for the envelope of each location whose `envelope` value it
does not have. It keeps a record only when `sha256` and `tag` or `value` are
those of the location's entry, and a file only when its bytes have the
SHA-256 asked for. Everything else is asked for again after the next check
for changes.

**Turns.** One answer is made at a time on the whole server, and eight more
users wait in the order they came, up to 60 seconds; with several slow
devices waiting, a later one can get `429` and asks again. Each user has one
request at a time, whatever number of devices. An answer that is not sent
30 seconds after its turn began is cut off: it has no `end` line or no last
part. The client keeps the whole records and files it got and asks for the
rest, with a smaller `maxBytes`. Such an answer is recorded as if all of it
had arrived. A device signed out while its request waited gets `401`. `503`
also means that the keys of encrypted accounts are not open on the server.

**Slow lines.** A full answer of 32 MiB needs a line of about 9 Mbit/s
(calculated); on a slower one the client lowers `maxBytes`. It is best chosen
from the speed of the last answer, so that an answer stays far below 30
seconds. `maxBytes` cannot split a single file or text:

- A **file** that is cut off even when asked for alone: get it with
  `GET /api/messages/{id}/raw`, which waits for no turn and can be continued
  with `Range`.
- A **text** that is cut off even when asked for alone: leave it out, go on
  with the others, keep it marked as missing and ask for it again later. A
  client never counts such a text as copied. Texts of ordinary mail have a
  few KB and fit any line. The largest, with 256 KiB of the message and
  1 MiB from its attachments, needs a line of about 0.35 Mbit/s, and about
  2 Mbit/s in the worst case, when JSON has to escape every character
  (calculated, not measured).

## Users and profile

The user and group endpoints are only for admins; other users get `403`,
before anything is looked up, and so do API keys. Admins cannot change their
own login with them (`403`); they use the profile endpoint, and change their
own group only on the command line or through another admin.

| Endpoint | Description |
|---|---|
| `GET /api/users` | All users: `name`, `admin`, `locked`, `mustChangePassword`, `twoFactorEnabled`, `passkeys` (a count), `apiKeys` (active keys), `accounts` (a count), `createdAt`, `lastLoginAt`, `self`, `group` (the user's [customer group](../guide/users.md#customer-groups), `{"id", "name"}`), `auditor`. |
| `POST /api/users` | Add a user with `{"name": "...", "admin": false}`. Answers `201 {"name", "password"}` with a generated password, shown only here. `"group"` is the id of the user's [customer group](../guide/users.md#customer-groups): needed while several groups exist (`400 "choose a group"`), otherwise the user joins the only one; an unknown id is `400 "unknown group"`. `"auditor": true` creates an [auditor](#auditors) (never with `admin`: `400`). |
| `POST /api/users/{name}/password` | Generate a new password (`{"name", "password"}`). The user is logged out and must change it at the next login. Their passkeys are removed and their API keys revoked too, unless the body says `{"removePasskeys": false}` or `{"revokeApiKeys": false}`. |
| `PATCH /api/users/{name}` | Exactly one of `{"admin": true\|false}`, `{"locked": true\|false}` or `{"group": id}` (`400` for none or more). `admin` answers `204`, `locked` `200 {"smtpCredentialsActive": n, "smtpJournalAddressesActive": j}`: for a lock, how many usable [SMTP secrets and journal addresses](#smtp-secrets) the smtp accounts the user owns have, which the lock does not stop, and how many of them are journal addresses (both `0` for an unlock); `409` for the last admin. `group` moves the user, with the accounts they own, into that [customer group](../guide/users.md#customer-groups) and ends every share that would then cross groups; it answers `200 {"sharesEnded": n, "grantsRevoked": m, "addressAccessEnded": k}` (all `0` when the user already was in the group, which writes no entry) and `400 "unknown group"` for an unknown id; `grantsRevoked` counts the [auditor grants](#auditors) of the user, as auditor or as owner, that the move revoked, `addressAccessEnded` the entries of [access by address](#access-by-address) that would have crossed groups. Audited as `user.group_change`, with the ended shares, revoked grants and ended entries. A `group` move is `409` (`separate_storage`) while one of the user's accounts uses its group's message store, and `409` (`storage_split_pending`) while one's store shares a message row with another store; see [Separate storage](../guide/users.md#separate-storage). `{"admin": true}` for an auditor is `409`. |
| `POST /api/users/{name}/2fa/reset` | Turn off the user's 2FA and end their sessions (`204`). |
| `DELETE /api/users/{name}/passkeys` | Remove all passkeys of another user and end their sessions (`204`). |
| `POST /api/users/{name}/separate-storage` | Give each account the user owns that uses its group's message store a store of its own; a background job then moves or copies its messages ([Separate storage](../guide/users.md#separate-storage)). Answers `200 {"separated": ["info", ...]}`, the accounts it switched, empty when none was on a group store. Admins only, also for their own user. Audited per account as `account.storage_separate`. The progress is in `GET /api/status`. |
| `GET /api/users/{name}/accounts` | The accounts the user owns, by name, removed ones too: `{"accounts": [{"name", "removed", "encryption", "ownStore"}]}` (`encryption`: `off`, `enabling`, `on`, `disabling`; `ownStore`: the account has a message store of its own). Accounts shared with the user are not listed. `404` for an unknown user. A session only. |
| `DELETE /api/users/{name}` | Remove a user, with their API keys (`204`). `409` while they own accounts, or for the last admin. Removing an [auditor](#auditors) first revokes their unrevoked grants and answers `200 {"grantsRevoked": [{"id", "label", "owner", "auditor"}]}`; the grants stay in their owners' lists without the auditor's name (`revokeReason: "user_removed"`). |
| `GET /api/api-keys` | Every user's API keys, like `GET /api/profile/api-keys` plus `user`. Never the keys themselves. |
| `DELETE /api/api-keys/{id}` | Revoke any user's key, also an own one (`204`). |
| `GET /api/admin/smtp-credentials` | Every smtp account's [SMTP secrets and journal addresses](#smtp-secrets), also of removed accounts, by account: like the account's list plus `account`, `username`, `owner` (empty without one) and `accountRemoved`. Never the secrets or addresses. |
| `DELETE /api/admin/smtp-credentials/{id}` | Revoke any smtp account's secret or journal address (`204`), for example after locking its owner. Audited as `smtp_credential.revoke` with `kind` and `by_admin`. |
| `GET /api/groups` | All [customer groups](../guide/users.md#customer-groups) by name: `{"groups": [{"id", "name", "users", "accounts", "createdAt", "deduplicate", "waiting", "deduplicateFixed", "quotaBytes", "bytes", "state", "encryptionDefault", "encryptionLocked", "noOfflineCopies"}]}`; `accounts` counts the accounts of the group's users, removed ones included. `deduplicate` is the group's [deduplication setting](../guide/users.md#deduplication) (`true`, `false`, or `null` while the group waits for its choice, then `waiting` is `true`); `deduplicateFixed` is `true` once an account has entered the group. `encryptionDefault` and `encryptionLocked` are the group's [content encryption](#content-encryption) default and lock; `noOfflineCopies` is `true` when devices cannot keep offline copies of its encrypted accounts. `quotaBytes` is the group's [storage quota](../guide/operations.md#storage-and-quotas) in message bytes (`null` without one), `bytes` its usage (each stored copy counted once; an upper bound between counts) and `state` its quota state (`ok`, `warn`, `full`, `overflow`). |
| `POST /api/groups` | Add a group with `{"name": "...", "deduplicate": false}` (name: 1 to 100 characters, without control characters; spaces at either end are removed; `deduplicate`: the [deduplication setting](../guide/users.md#deduplication), default `false`). Answers `201` with the group. `409` for a name a group has already, in any case. Audited as `group.add`, with the setting. |
| `PATCH /api/groups/{id}` | Exactly one of `{"name": "..."}`, `{"quotaBytes": n}`, `{"deduplicate": true\|false}`, `{"encryptionDefault": true\|false}`, `{"encryptionLocked": true\|false}` and `{"noOfflineCopies": true\|false}` (`400` for none, more than one or another field). `encryptionDefault` and `encryptionLocked` set the group's [content encryption](#content-encryption) default and lock, and `noOfflineCopies` whether offline copies of its encrypted accounts are ruled out, also while encryption is being switched on or off (`204`, also when unchanged; audited as `group.encryption` with `setting`, `from` and `to` when changed); the default on needs encryption at rest on (`409` `encryption_at_rest_off`) and creates the first content key. `deduplicate` changes the setting before the group's first account (`204`, audited as `group.deduplicate`); `409` (`group_setting_fixed`) once an account has entered the group, `409` (`group_choice_cli`) for a group that waits for its choice, which is made with `./archivum group set-deduplicate NAME on|off` ([Waiting groups](../guide/users.md#waiting-groups)). `name` renames the group (`204`; `409` for a name another group has; audited as `group.rename`). `quotaBytes` sets the group's [storage quota](../guide/operations.md#storage-and-quotas) in message bytes, a positive whole number, or removes it with `null` (`204`); `400` above the instance quota (`ARCHIVUM_STORAGE_QUOTA`) or above 1 EiB, the CLI's bound too. The storage gate applies it at once in the web server and within 10 seconds in every other process. Audited as `group.quota`, with the old and new value in bytes. `404` for an unknown id. |
| `DELETE /api/groups/{id}` | Remove a group without users (`204`). `409` while it has users, while a [legal hold](../guide/retention.md#holds-per-customer-group) names it (also a released one: `"a legal hold names the group, so it stays"`), and for the last group. Audited as `group.remove`. |
| `GET /api/profile/2fa` | `{"enabled", "required", "admin", "setupPending"}`. |
| `POST /api/profile/2fa/setup` | Start setup: `{"secret", "otpauthUri", "qrDataUrl"}` (a PNG data URL). `409` while 2FA is on. |
| `POST /api/profile/2fa/confirm` | Finish setup with `{"code": "..."}`. Answers `{"recoveryCodes": [...]}`, shown only here. `401` for a wrong code. |
| `POST /api/profile/2fa/recovery-codes` | New recovery codes with `{"code": "..."}`; the old ones stop working. |
| `DELETE /api/profile/2fa` | Turn 2FA off with `{"currentPassword": "...", "code": "..."}` (`204`). `403` when 2FA is required for this user. |
| `GET /api/profile/passkeys` | Own passkeys: `{"available", "origin", "max", "passkeys": [{"id", "name", "createdAt", "lastUsedAt"}]}`. |
| `POST /api/profile/passkeys/begin` | Start adding a passkey: `{"name": "...", "currentPassword": "...", "code": "..."}`; `code` (TOTP or recovery code) only with 2FA on. Answers `{"token", "publicKey"}` for `navigator.credentials.create()`. `401` for a wrong password or code (counts like a failed login), `409` for a name in use or 10 passkeys, or with `code: credentials_changed` when the user's password, 2FA or passkeys were changed meanwhile. |
| `POST /api/profile/passkeys/finish` | `{"token", "credential"}` → `201 {"name"}`. `409` for a passkey that is already registered or the limit, `400` for an expired token or a passkey that is not accepted. |
| `DELETE /api/profile/passkeys/{id}` | Remove an own passkey; all other sessions end. Answers `{"credentialId", "rpId"}` for `PublicKeyCredential.signalUnknownCredential()`. |
| `GET /api/profile/notifications` | Admins only (`403` for anyone else, before any lookup): the own addresses for [alert mail](../guide/email-alerts.md), `{"available", "email", "confirmed", "confirmedAt", "bounced", "pendingEmail", "codeExpiresAt"}`. `email` is the active address, `pendingEmail` a new one waiting for its code (`codeExpiresAt`). `available` is false without `ARCHIVUM_MAIL_URL`. |
| `PUT /api/profile/notifications` | Admins only: set a new address with `{"email": "...", "language": "de"\|"en"}` and mail a 6-character code to it (valid 30 minutes). It becomes `pendingEmail`; the active address keeps getting alert mail until the code is entered. `400` for anything but one address, `409` `mail_off`, `429` `code_limit` after 3 codes in an hour, `502` `mail_failed` when the relay did not take the code mail (the new address stays pending, the active one stays active). |
| `POST /api/profile/notifications/confirm` | Admins only: `{"code": "..."}` confirms the pending address, which replaces the active one. `400` `wrong_code`; `409` `no_code` (no address waits, or its code expired) or `code_spent` (5 tries). |
| `DELETE /api/profile/notifications/pending` | Admins only: cancel the pending address and its code; the active address stays (`204`). Audited as `profile.notify_email_cancel`. |
| `DELETE /api/profile/notifications` | Admins only: remove both addresses, the active and the pending one (`204`). |
| `GET /api/profile/api-keys` | Own API keys, also revoked and expired ones for 30 days: `{"max", "keys": [{"id", "name", "hint", "scopes", "createdAt", "expiresAt", "lastUsedAt", "revokedAt", "state"}]}`. `hint` is the last 4 characters, `state` is `active`, `expired` or `revoked`. |
| `POST /api/profile/api-keys` | Create a key: `{"name": "...", "scopes": ["read", "sync"], "expiresInDays": 90, "currentPassword": "...", "code": "..."}`. `expiresInDays` from 1 to 3650, or `null` for no expiry; `code` only with 2FA on. Answers `201` with the listed fields and `key`, shown only here. `401` for a wrong password or code (counts like a failed login), `409` for a name in use or 20 active keys, or with `code: credentials_changed` when the user's password, 2FA or passkeys were changed meanwhile, `400` for an unknown scope or `metrics` with another scope, `403` for `metrics` from a user who is not an admin (before the password is checked). |
| `DELETE /api/profile/api-keys/{id}` | Revoke an own key (`204`). No password needed. |
| `PATCH /api/profile` | Change the own web UI settings: `{"language": "de", "locale": "de-AT"}`, one or both. `language` is `auto` or a language code (`de`, `pt-BR`), `locale` is `auto` or a BCP 47 tag for dates and numbers. The UI treats values it has no use for like `auto`. Answers `204`, also when nothing changed; `400` for an empty body, an unknown field or an invalid value. The settings are read from `user` in `GET /api/session`. |
| `PUT /api/profile/password` | Every user: `{"current": "...", "new": "..."}`. `401` for a wrong current password (counts like a failed login, then `429`), `400` for a new password that is too short or unchanged, `409` with `code: credentials_changed` when the user's password, 2FA or passkeys were changed meanwhile. Other sessions end. |

After logging in with a generated password, `GET /api/session` reports
`"mustChangePassword": true`, and every other endpoint except
`PUT /api/profile/password` answers `403` with `"passwordChangeRequired": true`.

A user who must use 2FA but has not set it up (admins always, everyone with
`ARCHIVUM_REQUIRE_2FA=true`) gets `"twoFactorRequired": true` and
`"twoFactorEnabled": false` from `GET /api/session`. Until setup is done,
every endpoint except `GET /api/profile/2fa`, `POST /api/profile/2fa/setup`
and `POST /api/profile/2fa/confirm` answers `403` with
`"twoFactorSetupRequired": true`. The password change comes first.

## Write requests

`POST`, `PATCH` and `DELETE` requests with a session are only accepted with:

- `Content-Type: application/json` (also for requests without a body), and
- an `Origin` header that matches the server. Browsers send it on their own;
  with curl, add it yourself.

```sh
curl -b cookies.txt -X POST http://localhost:8080/api/sync \
  -H 'Content-Type: application/json' -H 'Origin: http://localhost:8080'
```

Requests with an API key or a device token need neither: the key is a
header that a web page on another site cannot add, unlike a cookie, which
the browser sends on its own. A body, where an endpoint reads one, must
still be JSON. The two endpoints of [devices](#devices-native-clients)'
apps, `POST /api/device/token` and `POST /api/device/revoke`, are the
exception: they take a form body and refuse any request with an `Origin`
header.

## Browser requests

A browser says with its [Fetch Metadata](https://developer.mozilla.org/en-US/docs/Glossary/Fetch_metadata_request_header)
headers what a request is for. Requests to `/api` answer `403`
`{"error": "request not allowed from this context"}` when they are

- a prefetch (`Sec-Purpose: prefetch`),
- a navigation (`Sec-Fetch-Mode: navigate`, or `Sec-Fetch-Dest` `document`,
  `iframe`, `frame`, `embed` or `object`), except a `GET` or `HEAD` of
  `/api/messages/{id}/html`, `/api/messages/{id}/raw`,
  `/api/messages/{id}/parts/{n}` and `/api/openapi.json` whose
  `Sec-Fetch-Site` is absent, `same-origin` or `none` (the app's own links,
  a typed address, a bookmark). A navigation from another site
  (`Sec-Fetch-Site` `cross-site` or `same-site`) gets `403` even for these
  routes, so over HTTPS or on `localhost` a link elsewhere that redirects
  back to the archive cannot open them; or
- for anything but a fetch (`Sec-Fetch-Dest` other than `empty`: an image,
  a style sheet, a font and so on).

The check comes first, so such a request writes no audit entry. It keeps an
HTML mail, which runs with the app's origin, from reaching the API; see
[HTML mail](./security.md#html-mail). Requests without these headers, from curl,
scripts and API clients, are not affected. Browsers send them only over HTTPS
and to `localhost`, so over plain HTTP on any other address (a LAN or VPN
address) the check does not apply; see
[Plain LAN access](./security.md#plain-lan-access).

## Audit log

Searches, opened messages, downloads, logins and changes are recorded in the
[audit log](../guide/audit-log.md). If an entry cannot be written, the request
answers `503` with `{"error": "the audit log cannot be written; nothing was
done"}` and nothing happens: no message data is sent, no change is saved, no
session is created. A logout always works.

| Endpoint | Description |
|---|---|
| `GET /api/audit` | The log, newest first: `{"entries": [{"id", "at", "actor", "user", "apiKey", "device", "action", "target": {"type", "id", "name", "subject"}, "clientIp", "userAgent", "details", "viaShare", "group": {"id", "name", "removed"}}], "nextCursor"}`. A user gets their own entries and other users' reads of the accounts they [shared](#shared-accounts), marked `"viaShare": true`; admins every user's. `apiKey` and `device` name the API key or the device of an entry with actor `api_key` or `device`. A `viaShare` entry keeps `actor` (`session`, `api_key` or `device`) but has no `clientIp`, `userAgent`, `apiKey` or `device`, and its details only `via_accounts` with the viewer's own accounts (`{"id", "owner", "key", "n"}`), plus the terms of a first page that named the account, or `search` (true or false) for further pages and for lists that did not name it; see [Audit log](../guide/audit-log.md#shared-accounts). An entry of one of the viewer's auditor grants by the auditor or by someone else is also marked `"viaAuditor": true`: its details keep the grant (`auditor_grant`), the search terms, the login method and reason and what a grant change was, and a user who is neither the viewer nor the auditor (an admin, the command line) is shown as `"operator"`. `subject` is the subject of a target message, only if the viewer may read that message too. Parameters: `since` (default 30 days ago) and `until` (default now; a plain date includes that day) as `YYYY-MM-DD` or RFC 3339; without `until`, a `since` after now gives an empty page; with both, `since` must be before `until` (`400`). Further parameters: `action` (repeatable: a group `login`, `search`, `read`, `export`, `accounts`, `users`, `profile`, `api_keys`, `devices`, `sync`, `retention`, `auditor`, or an action such as `message.open`), `grant` (an [auditor grant](#auditors)'s id: only its entries; owners name their own grants, an unknown and another owner's id both give `404 "no such grant"`; admins any grant, an unknown id gives `400`), `cursor` (the `nextCursor` of the previous page), `limit` (1–500, default 100). Admins only: `user` (a user's name; `404` if there is none) and `actor` (`session`, `api_key`, `device` or `cli`), both repeatable, up to 100 `user` values; empty values and repeats are ignored. Several values form a union: an entry matches if its user is one of `user` or its actor is one of `actor`, so `user=alice&actor=cli` lists alice's entries and the command line's. Also admins only: `group`, a [customer group](../guide/users.md#customer-groups)'s id for its entries, or `none` for the entries without a group (from before 1.4.0, and instance-level ones); it intersects with `user` and `actor`. A removed group's id still selects the entries that carry it; a malformed value, or an id that neither a group nor an entry has, gives `400`. In an admin's page each entry with a group has `group`; a removed group has no `name` and `"removed": true`; see [Audit log](../guide/audit-log.md#customer-groups). Others never get `group`. From other users `403` for `user`, `actor` or `group`, before any value is checked. Sessions only, not with an API key. Reading the log writes no entry. |

Account management and sync need `ARCHIVUM_SECRET_KEY` on the server;
without it these endpoints answer `503` and `GET /api/accounts` reports
`"manage": false`. See [Security](./security.md) for why.

## Retention and legal holds

Admins only (`403` otherwise), sessions only. Rules alone delete nothing.
See [`retention` and `hold`](./cli.md#retention) on the command line.

| Endpoint | Description |
|---|---|
| `GET /api/retention/rules` | `{"rules": [{"id", "accountId", "account", "accountKind", "accountRemoved", "owner", "group", "folder", "years", "timeZone", "note", "createdAt", "createdBy"}], "accounts": [{"id", "name", "kind", "removed", "owner", "group", "folders"}], "groups", "minYears", "defaultTimeZone"}`. `folder` is empty for every folder; `createdBy` is empty for the command line. `accounts` lists every account to choose from. `group` is the [customer group](../guide/users.md#customer-groups) of the account's owner, `{"id", "name"}`, or `null` without an owner; `groups` lists every group by name, `[{"id", "name"}]`. |
| `POST /api/retention/rules` | `{"accountId", "folder", "years", "timeZone", "note", "force"}`: `201 {"id"}`. `years` from 1 to 100; under `minYears` (6) only with `force: true`. `timeZone` defaults to `Europe/Berlin`. `409` if the account (or folder) has a rule, `400` for an unknown account or time zone. |
| `DELETE /api/retention/rules/{id}` | Remove a rule (`204`). |
| `GET /api/legal-holds[?released=1]` | `{"holds": [{"id", "name", "reason", "user", "accountId", "account", "accountOwner", "group", "coveredGroup", "filter", "since", "until", "matchedAt", "matched", "createdAt", "createdBy", "releasedAt", "releasedBy", "releaseNote"}]}`, active ones, and released ones too with `released=1`. `group` is the [customer group](../guide/users.md#customer-groups) the hold names, `coveredGroup` the group whose mail it covers (that one, or the group of its user or account's owner); both `{"id", "name"}` or `null` (`coveredGroup` `null`: every group). `matched` is the number of messages the filter matched so far (the hold keeps all mail in its scope), only for a hold on the caller or on one of their own accounts; it is `null` for every other hold (other users, their accounts, groups, the instance). |
| `POST /api/legal-holds` | `{"name", "reason", "user", "accountId", "group", "filter": {"q", "from", "to", "attachment", "hasAttachment"}, "since", "until", "all"}`: `201 {"id", "matched"}`. The hold keeps all mail of its `user`, `accountId`, `group` and period; every one that is set must match. `until` is exclusive. `group` is a customer group's id: the hold covers the accounts of its users, also of users who join it later; `400 "unknown group"` for an unknown id, `400` when `user` or `accountId` is not in the group. A `filter` is matched at once and does not limit what is kept. It searches headers and text: `to` matches To and Cc only, never envelope (BCC) recipients. A `filter` is taken only over the caller's own mail: the hold names the caller as `user`, and one given as `accountId` is stored with the caller as its user too, so it covers the account only while they own it. A filter over other users' mail, an account without owner, a customer group or the whole archive is `403` (`filter_hold_cli`); nothing is stored or recorded then: the operator adds it with `./archivum hold add`. `matched` is the number of messages the new hold's filter matched, only for a hold on the caller or on one of their own accounts; it is absent otherwise, and when matching failed. Without any condition the hold covers the whole archive and needs `all: true`. |
| `POST /api/legal-holds/{id}/release` | `{"note"}` (required): `204`. `409` if it is released already. |
| `GET /api/retention/runs` | The last 50 [deletion runs](./cli.md#deletion), newest first: `{"runs": [{"id", "state", "createdAt", "createdBy", "candidates", "bytes", "confirmedAt", "confirmedBy", "finishedAt", "deleted", "kept"}]}`. `state` is `proposed`, `confirmed` (deleting), `done` or `cancelled`. |
| `POST /api/retention/runs` | Propose a run (`201`, the run). Deletes nothing. `409` while another run is open. |
| `GET /api/retention/runs/{id}` | `{"run", "groups": [{"owner", "account", "folder", "group", "year", "messages"}], "candidates": [{"sha256", "size", "retainUntil", "state"}], "listed"}`: the pending candidates by place and the year their period ended, and up to 1000 candidates by hash. No subjects or senders; `retention show` on the command line has them. |
| `POST /api/retention/runs/{id}/confirm` | `{"count"}`, the run's number of candidates: `202`, and the web server deletes in the background; poll the run. `400` for another number, `409` if the run is not proposed. |
| `POST /api/retention/runs/{id}/cancel` | Drop a proposed run (`204`). |

## Messages

| Endpoint | Description |
|---|---|
| `GET /api/messages` | List or search messages, newest first. |
| `GET /api/messages/{id}` | Headers, plain text, attachment list and every location (account, folder, UID, flags, `superseded`, `goneAt`, `lastSeenAt`). A superseded location is from before the folder's `UIDVALIDITY` changed (the server renumbered it); current locations come first. `goneAt` is when a [reconcile](../guide/syncing.md#reconcile) found the location missing on the server (`null` while it is there or before the folder was reconciled); `lastSeenAt` is when the server last listed it. Also `thread` (the thread key) and, for a reply, `inReplyTo` (the Message-ID it answers, without angle brackets). A location in an smtp account has an `envelope`: `mailFrom`, `rcptTo` (the original recipients, BCC included), `receivedAt`, `clientIp` and `helo`; other locations have `null`. `filled` is true for a location in an smtp account without an envelope: a [fill](#fills) copied it from IMAP or [`import --journal`](../guide/importing.md#into-an-smtp-account) imported it from files, so BCC recipients are unknown. `fill` names that fill and its mailbox, `{"id", "username", "host"}`; `import` names that import of files and its label, `{"id", "label"}`. Both are `null` for other locations, and when unknown. `retainUntil` is when the [retention period](./cli.md#retention) ends, per location and for the message (the latest over the user's locations); `null` when no rule covers a location, so it is kept for ever. Admins also get `onHold` on their own locations and for the message (any own location on hold): an active legal hold's filter found it, or an active hold without a filter covers it. `false` does not mean that it can be deleted. Locations in [shared accounts](#shared-accounts) never have it. `owner` is the owner's user name for a location in a shared account, `null` for the user's own. `remoteImagesRefused` is true when the HTML body has inline SVG or MathML, so `/html?images=1` loads no remote images. |
| `GET /api/messages/{id}/conversation` | The conversation of the message; see below. `404` like `GET /api/messages/{id}`. |
| `GET /api/messages/{id}/html[?images=1]` | The HTML body for a sandboxed iframe. Scripts are blocked (`script-src 'none'`); the sandbox allows the same origin, so the web UI can size the frame to the mail, but never scripts. Remote images only with `images=1`. Inline `cid:` images (PNG, JPEG, GIF, WebP; up to 10 MiB per message) are embedded as `data:` URLs; others become `data:,`. Then declarative shadow roots and `srcdoc` frames are neutralized in the bytes as served: attribute names starting with `shadowroot` on `<template>` and `srcdoc` on `<iframe>` get the prefix `data-`; the rename changes no other byte. URLs in the mail's CSS (`style` attributes, SVG attributes such as `fill`, `<style>`) are made inert: `data:,` goes in front of every `url()` that is not a `data:` URL or `#…`, and `_` before the parenthesis of every CSS function not known to load nothing. With `images=1`, a mail with inline SVG or MathML (the bytes `<svg` or `<math`, in any case, anywhere in the served HTML) or whose CSS could still load an image gets no remote images (`img-src data:`); the mail is still shown. Requests the frame makes to `/api` (images, links) are refused with `403`; see [Browser requests](#browser-requests). |
| `GET /api/messages/{id}/raw` | The original `.eml`. |
| `GET /api/messages/{id}/parts/{n}` | One attachment. PNG, JPEG, GIF and WebP are shown inline; everything else is a download. |

`{id}` is the SHA-256 of the message file.

Query parameters of `GET /api/messages`:

| Parameter | Description |
|---|---|
| `q` | Full-text query over subject, sender and body; see [Search](../guide/web-ui.md#search). Prefixes such as `to:` are parsed by the web UI, not here. |
| `account`, `folder` | Only messages found in this account or folder. `account` is the name of an own account, or `owner/name` (the `key` in `GET /api/accounts`) for one shared with the user; an unknown account lists nothing. |
| `from` | Part of the sender's name or address, in any case. |
| `to` | Part of a name or address in To or Cc, in any case, or of an envelope recipient of the user's smtp accounts (which includes BCC recipients). Bcc headers are not stored. |
| `attachment` | Part of an attachment's file name, in any case. Implies `has=attachment`. |
| `has` | Only `attachment`: messages with at least one attachment. |
| `after`, `before` | Date range. `after` is inclusive, `before` exclusive. `YYYY-MM-DD` means midnight UTC; RFC 3339 with an offset (`2024-01-01T00:00:00%2B01:00`, the `+` encoded as `%2B`, since a raw `+` in a query string is a space) sets another start. The web UI sends the first instant of the local day this way. |
| `group` | `1`: one row per conversation, the newest message of it that matches all other parameters. `0` or empty: one row per message. |
| `thread` | Only the messages of this conversation: a `thread` value from a grouped row or a message. At most 2000 bytes. |
| `gone` | `1` or `true`: only messages no longer on any server. They have locations in the user's IMAP accounts (with `account`, in that account), and all of those are gone. Messages only in import accounts are never listed. |
| `limit` | Page size, 1 to 200, default 50. |
| `cursor` | The `nextCursor` of the previous page. |

`from`, `to` and `attachment` take at most 200 characters each. All filters
combine. `400` for a longer value, a `has` other than `attachment`, a
`group` other than `0` or `1`, a `gone` other than `1`, `true`, `0` or
`false`, a longer `thread`, an invalid date, or
`after` later than `before`.

The response is `{"messages": [...], "nextCursor": "..." | null}`. Each
message has `id`, `size`, `subject`, `from`, `sentAt`, `sortAt`,
`hasAttachment` and, for searches, a `snippet` in which matches are marked
with U+E000 (start) and U+E001 (end). When the message itself (subject,
sender, body) does not match and the text of an attachment does, the row
has `matchedAttachment: {"part": n, "filename": "..."}`, the matching
attachment with the lowest part index (as in `parts`; `filename` is empty
if it has none), and the snippet comes from that attachment's text. With `group=1` each row also has
`thread` and `count`, the number of the conversation's messages that match;
`thread=` with the same other parameters lists exactly those. The cursor
works the same in both modes. A row that `gone=1` would list (with
`account`, in that account) has `"gone": true`; other rows leave it out,
and so does `GET /api/messages/{id}`.

Recipients, attachment names, `hasAttachment` and conversations of messages
archived before they were recorded are empty until `reindex` has run; see
[Upgrades](../guide/operations.md#one-time-steps). Until then, each such
message is a conversation of its own.

### Conversations

A message's conversation (its thread key) is the first ID in its
`References` header, else its `In-Reply-To`, else its own `Message-ID`, else
the message alone. Subjects are not used.

`GET /api/messages/{id}/conversation` answers
`{"messages": [...], "total": N, "truncated": false}`, oldest first: the
messages of the conversation, plus the message it answers and its replies
even when they belong to another conversation (a reply with only an
`In-Reply-To` to a message in the middle of a conversation). Each entry has
`id`, `subject`, `from`, `sentAt`, `sortAt` and `relation`: `self`, `parent`
(the message it answers), `reply` (answers it or names it in `References`)
or `thread`. At most the newest 200 are listed; `total` counts all, and
`truncated` says that older ones were left out.

Only messages found in the user's own and shared accounts are listed or
counted, in conversations, grouped rows and `thread=` alike.

## Accounts

| Endpoint | Description |
|---|---|
| `GET /api/accounts` | All accounts with `kind` (`imap`, `import` for mail imported from files, or `smtp` for mail a mail server delivers over SMTP), server settings (never the password), folders with message counts and the hierarchy `delimiter` (`/` or `.` as the IMAP server reports it, `""` if it has none, `null` until the folder's first sync after the upgrade; always `/` for import and smtp accounts), and the sync state. Import and smtp accounts have an empty `host`, `tls` and `username` and `port` 0; import accounts have `enabled` false. smtp accounts list their `addresses` and `lastReceivedAt`, when they last accepted a message (`null` before the first); other kinds have `[]` and `null`. The response's `smtp` is `null` when `ARCHIVUM_SMTP_LISTEN` is empty; when the SMTP server is on it is `{"auth", "microsoft"}`: `auth` is the mode of `ARCHIVUM_SMTP_AUTH`, `required` (mail servers log in with an [SMTP secret](#smtp-secrets)) or `off`; `microsoft` is `true` when `ARCHIVUM_SMTP_MICROSOFT_NETWORKS` is set, so Exchange Online can deliver to [journal addresses](#smtp-secrets); for admins only, `hostname` is `ARCHIVUM_SMTP_HOSTNAME`, the domain of the journal addresses. smtp accounts also have `fill`, their latest [fill](#fills) (`null` without one), `fills`, their recurring fills and the latest one, and `firstReceived`, the first message they received that is still stored (`{"at", "subject"}`, `null` without one); other kinds have `null`, `[]` and `null`. `purging` is `true` while a removed account is being [deleted completely](../guide/accounts.md#deleting-a-removed-account-completely), and `purge` then has the progress (`{"id", "expected", "locations", "deleted", "kept"}`; `null` otherwise). `sharedWith` lists the users an account is [shared](#shared-accounts) with (`[{"user", "since"}]`). `auth` is how an account signs in, `password` or `oauth2`; an `oauth2` account has its `provider` (`microsoft` or `google`, otherwise `null`), and `reconnectNeeded` is `true` while the provider refuses its grant and it waits for a [new sign-in](#sign-in-with-microsoft-or-google). `switchTo` is `google` for a password account on the configured Google provider's IMAP server (`imap.gmail.com`), which its owner can switch to Google sign-in, otherwise `null`. `encryption` is the account's content encryption (`off`, `enabling`, `on`, `disabling`; see [`PUT /api/accounts/{name}/encryption`](#content-encryption)), `encryptionProgress` its open run (`{"direction", "rowsTotal", "rowsDone", "waiting", "waitingRows"}`, `direction` `on`, `off`, or `reseal` after `./archivum encryption rekey`, `waiting` `null` or why it waits: `separation`, `split`, `file`, `deferred`; `null` without a run), `encryptionLocked` whether the owner's customer group refuses switching it off, and `ownStore` whether it writes into a message store of its own. The response's `oauthProviders` lists the providers this server is configured for, `[{"id", "name"}]` (empty for a user who cannot add accounts), and, for admins only, `oauthRedirectUri` is the redirect URI to register with them. The response's `shared` lists the accounts other users shared with the user: `key` (`owner/name`), `name`, `owner`, `kind`, `enabled`, `removed`, `folders` (with counts, `lastSyncedAt` and `lastReconciledAt`), `auth`, `provider` and `reconnectNeeded` as above (the reader sees that the owner has to sign in again; only the owner can), and `encryption` as above (the reader's search works differently in an encrypted account; the reader cannot switch it), nothing else: no server, login, sync errors or sync health. |
| `POST /api/accounts` | Add an account. The login is checked first; the first sync starts right away. With `{"kind": "smtp", "name": "journal", "addresses": ["archive@archive.local"]}` (admins only, otherwise `403`) it adds an smtp account: no server fields, no login check; `409` names an address another account receives for. With `{"auth": "oauth2", "flow": "…", "name": "…"}` it saves the account of a finished [sign-in](#sign-in-with-microsoft-or-google). |
| `PATCH /api/accounts/{name}` | Change some fields, including `name` to rename the account. `addresses` replaces an smtp account's list (admins only; `409` on other kinds). A new `host`, `port`, `tls` or `username` needs `password` too (`400` without it; equal values do not count as new). A new connection or password is checked with a login first; if that fails, nothing changes. All fields are saved together or not at all. `409` when the name is taken or when the account was changed since it was loaded (reload and try again). Works while the account is being synced; the change applies from the next sync. |
| `PUT /api/accounts/{name}/encryption` | Switch the account's [content encryption](#content-encryption): `{"on": true}`, or `{"on": false, "currentPassword": "...", "code": "..."}`; `?owner=USER` names another user's account; the web UI sends it from the user's page on the Users page. Answers `200 {"encryption", "changed", "separation"}`. |
| `DELETE /api/accounts/{name}` | Remove the account. Returns `{"result": "removed"}` if archived mail was kept, `{"result": "deleted"}` if the account had none. `409` while the account is being synced or filled. |
| `GET /api/accounts/{name}/purge` | Admins only (`403`), own accounts only (other users' are `404`). What [deleting the removed account completely](../guide/accounts.md#deleting-a-removed-account-completely) would do, without changing anything: `locations` removed, `messages`, `deleted` (only in this account; the number to type) with `deletedBytes`, `kept` (also in other accounts) with `keptIn` (`[{"owner", "account", "messages"}]`, the caller's own other accounts only) and `keptByOthers` (of `kept`, the messages in none of the caller's other accounts, only in accounts the caller does not own; they are counted, never named), `grace` (`ARCHIVUM_RETENTION_FILE_GRACE`, `"168h0m0s"`), `blockers` (`notRemoved`, `syncing`, `purgeOpen`, `rules` `[{"id", "folder", "years"}]`, `holds` `[{"id", "name", "released", "namesAccount"}]`, and `messages` naming them) and `purge`, the account's confirmed purge while it is being executed (`{"id", "state", "expected", "locations", "deleted", "kept"}`, otherwise `null`). |
| `POST /api/accounts/{name}/purge` | Confirm it with `{"count": N}`, the preview's `deleted`. Answers `202` with `{"purge": id}`; the web server's retention job deletes in the background, and `purging` in `GET /api/accounts` is `true` until it is done, with the progress in `purge`. `400` without `count`; `409` names the blocking rules and holds, an open purge or a changed account, or says the number changed (with `deleted`, the current number: review again); `503` without the retention job. |
| `GET /api/accounts/{name}/server-folders` | The account's folders, live from the IMAP server: `name`, `specialUse` (role) and `selected`. |

Import accounts only take a rename and a `DELETE`; smtp accounts also take
`enabled`. These answer `409` `import and smtp accounts have no server: …`
for them: sync, `server-folders`, and a `PATCH` with other fields (for import
accounts, `enabled` too). The addresses of an smtp account are changed with
`./archivum account smtp-addresses`.

Body of `POST` and `PATCH` (in a `PATCH`, missing fields keep their value):

```json
{
  "name": "personal",
  "host": "imap.example.com",
  "port": 993,
  "tls": "tls",
  "username": "me@example.com",
  "password": "…",
  "enabled": true,
  "excludedFolders": ["Spam", "Trash"]
}
```

`name` renames the account in a `PATCH`. In a `POST`, if the server marks
folders as trash or spam and they would be archived, the account is not
saved: the answer is `409` with
`{"error": "…", "suggestedExclusions": ["Trash", "Spam"]}`. Send the request
again with `"confirmFolders": true`, with or without those folders in
`excludedFolders`. `excludedFolders` replaces the folder
selection: everything except these folders is archived.

An `oauth2` account's server, user name and password come from its
provider and its sign-in: a `PATCH` of `host`, `port`, `tls`, `username` or
`password` answers `409` and changes nothing, and `auth` or `flow` in a
`PATCH` answers `400`. A new sign-in replaces its grant.

`syncInterval` sets an IMAP account's own sync interval: `default`, `manual`
or a Go duration of whole minutes such as `30m` or `1h30m`, from `5m` (or
`syncIntervalMin`, if higher) to `720h`. Other values answer `400`; import and
smtp accounts `409`. A value equal to the stored one is accepted and changes
nothing, so a value stored before `ARCHIVUM_SYNC_INTERVAL_MIN` was raised
can be sent back. A change needs no login check and applies at the next
minute's check of the schedule.

### Sign-in with Microsoft or Google

An IMAP account at Microsoft or Google can sign in with OAuth2 instead of a
password, for each provider the operator
[configured](./configuration.md#sign-in-with-microsoft-and-google). A sign-in
is a flow: the page starts it, the browser signs in at the provider, which
sends it back to `/oauth/callback?code=…&state=…`, and the page there
finishes it. Sessions only, by users who can add accounts.

| Endpoint | Description |
|---|---|
| `POST /api/oauth/flows` | Start a sign-in: `{"provider": "microsoft"\|"google"}` for a new account, plus `"account": "name"` to reconnect an own OAuth account of that provider or to switch an own Gmail account with a password (on `imap.gmail.com`) to Google. Answers `200 {"authorizeUrl"}`, where the page sends the browser. `400` for a missing or unknown provider, `409` for one not configured, an account that cannot use it, or a page opened at another address than `ARCHIVUM_PUBLIC_URL` (`code: oauth_origin`: the provider would send the browser to the public URL, where the session cookie is not), `404` for an unknown account (also one only shared with the caller), `429` (`code: oauth_flows`) with 5 sign-ins of the user in progress, or 1000 on the server. |
| `POST /api/oauth/flows/finish` | Finish it with what the provider sent back: `{"state", "code"}`. The code is exchanged, with the flow's PKCE verifier, for a grant; the grant must include mail access (else `409`, `code: oauth_scope`; the same sign-in can be repeated) and name its mailbox, and a login with it is checked ([Login checks](#login-checks), `422`). For a new account it answers `200 {"result": "pending", "provider", "username", "suggestedName", "suggestedExclusions", "expiresAt"}`: the grant waits in the flow until `POST /api/accounts` saves the account, by `expiresAt`. For a reconnect or switch it answers `200 {"result": "reconnected"\|"switched", "provider", "account"}` and queues a sync of an enabled account. A reconnect needs the same mailbox as before (the provider's account ID), a switch Google's verified address equal to the account's user name (without case); another mailbox is `409` (`code: oauth_other_mailbox`) and changes nothing. `404` (`code: oauth_flow`) for an unknown, expired or used state, also one of another user or another session; `409` (`code: oauth_refused`) when the provider refuses the code; `502` when it cannot be reached or its answer is not usable (no refresh token, no mailbox). |

To save a new account, send `POST /api/accounts` with `{"auth": "oauth2",
"flow": "<the state>", "name"}`, and `excludedFolders`, `confirmFolders`,
`syncInterval` and `enabled` as for any account; `host`, `port`, `tls`,
`password`, `kind` and `addresses` are `400`, and `username` may only
replace the suggested one. The server is the provider's
(`outlook.office365.com` or `imap.gmail.com`, port 993, TLS). The login is
checked again; `404` (`oauth_flow`) when the flow is gone or of another
session, `409` (`oauth_flow`) before it was finished. The flow is used up
by the save, the reconnect or the switch, and expires 10 minutes after its
start; it lives in the browser session that started it.

No answer, log line, audit entry or sync error holds a token, code, state,
PKCE verifier or client secret; the only answer with the state is the
`authorizeUrl` of the start. Audited as `account.add` (with `auth` and
`provider`) and `account.change` (field `oauth`, with `provider`, and for a
switch `auth` from `password` to `oauth2`).

### Login checks

A login check connects to the IMAP server and lists its folders: adding an
account, a `PATCH` with a new connection or password, `server-folders`, and
a fill's folders, start, switch-on and resume. A failed check answers `422`
(`server-folders`: `502`) with a fixed English `error` and a `code` naming
the category: `imap_connect`, `imap_tls`, `imap_login`, `imap_timeout` (also
when the check's minute runs out), `imap_server`, `imap_protocol`,
`imap_limit` (also when the check reads more than its limit) or
`imap_blocked` (the server has an internal address that is not allowed;
nothing was sent). The server's
own text is only in the server log. Checks are limited
([Security](./security.md#login-checks)); a refused check answers `429` with
`Retry-After`, `retryAfter` and `code: too_many_checks`, before it connects.

### SMTP secrets

A mail server logs in to the SMTP server of an smtp account with the user
name `smtp-<account id>` and a secret (`mas_` and 52 characters). The
account's owner manages them, and must be an admin (otherwise `403`, also
for an own account); another user's account is `404`, an account of
another kind or a removed one `409`. Sessions only. Any admin also lists and
revokes every account's secrets with `/api/admin/smtp-credentials`
([Users and profile](#users-and-profile)). The command line does the same
with [`./archivum account smtp-secret`](./cli.md#smtp-secrets).

A journal address is the second kind of SMTP credential, `kind` `journal`
(secrets are `login`): the address Exchange Online delivers the account's
journal reports to without a login, so its local part (`journal-` and 52
characters) is the secret. It is created on the same route with
`"kind": "journal"`, under the same checks, shown once and stored only as
its SHA-256 and last 4 characters. Journal addresses rotate like secrets,
separately from them: at most two of each kind are usable. Neither kind
works as the other. Revoked and expired journal addresses are never usable
again; the archive keeps them, unlisted after 30 days, until the account is
purged.

| Endpoint | Description |
|---|---|
| `GET /api/accounts/{name}/smtp-credentials` | `{"username": "smtp-42", "credentials": [{"id", "kind", "hint", "createdAt", "expiresAt", "lastUsedAt", "revokedAt", "state"}]}`, secrets and journal addresses, newest first; revoked and expired ones for 30 days after their end. `kind` is `login` or `journal`; `hint` is the last 4 characters; `state` is `active` (the current one of its kind), `expiring` (superseded, usable until `expiresAt`), `expired` or `revoked`. |
| `POST /api/accounts/{name}/smtp-credentials` | Create a secret: `{"currentPassword": "...", "code": "...", "graceDays": 7}`, or a journal address with `"kind": "journal"`; `code` (TOTP or recovery code) only with 2FA on. The current one of the same kind stays usable for `graceDays` (0 to 30, default 7; 0 revokes it at once), and one that was already expiring is revoked, so at most two of each kind are usable. Answers `201 {"username", "secret", "credential", "previous": [{"id", "expiresAt"\|"revokedAt"}]}`; `secret` is the secret, or the journal address's local part, shown only here, and only its SHA-256 is stored. For a journal address, `address` is the whole address, the local part at `ARCHIVUM_SMTP_HOSTNAME` (left out while the SMTP server is off or `ARCHIVUM_SMTP_HOSTNAME` is not set). `401` for a wrong password or code (counts like a failed login), `400` for `graceDays` out of range or another `kind`. Audited as `smtp_credential.create` (`credential_id`, `kind`, `hint`, `grace_days`, `superseded`). |
| `DELETE /api/accounts/{name}/smtp-credentials/{id}` | Revoke a secret or journal address of the account at once (`204`). No password needed. `404` for one of another account or one already revoked. Audited as `smtp_credential.revoke` (`credential_id`, `kind`, `hint`). |

Locking the owner does not stop the secrets or journal addresses: the mail
server keeps delivering, so no journal copy is lost. Revoke them, or create
a new one of the same kind with `graceDays` 0, when someone who knows one
should no longer deliver.

### Content encryption

`PUT /api/accounts/{name}/encryption` switches an account's content
encryption: its messages' subjects, addresses, bodies, attachment texts and
envelopes are stored sealed in the database, and the worker converts the
existing ones in the background (`encryptionProgress` in `GET
/api/accounts`). The operator's command is `./archivum account encrypt`
([CLI](./cli.md#accounts)). A session only; auditors get `403` and an
`auditor.denied` entry.

- **On** (`{"on": true}`): the account's owner, when the account has a
  message store of its own (`ownStore`), or an admin (`?owner=USER` for
  another user's account; the web UI sends it from the user's page on the
  Users page, which lists the user's accounts with
  `GET /api/users/{name}/accounts`). An account on its group's message store is
  first separated, which only an admin starts: `403`
  `encryption_needs_admin` for its owner. `409` `encryption_at_rest_off`
  while encryption at rest is off. The first switch creates the content
  key.
- **Off** (`{"on": false, "currentPassword": "...", "code": "..."}`): only
  the account's owner; admins and users it is shared with get `403`
  `encryption_owner_only`. `409` `encryption_locked` while the owner's
  customer group locks it (`encryptionLocked`;
  `PATCH /api/groups/{id}` with `encryptionLocked`, or
  `./archivum group set-encryption NAME --lock off`). Then the password and,
  with 2FA on, a TOTP or recovery code: `401` for a wrong one (counts like
  a failed login). The checks run in this order, so a request refused with
  `403` or `409` spends no login attempt.

It answers `200 {"encryption", "changed", "separation"}`: the state after
the request, `changed: false` when the account was already switched that
way (then without `separation`), and `separation: true` when the account
got a store of its own for it. `404` for an account the caller neither owns nor, with `?owner=`, may
see; `409` without a code for a removed account. Each switch is audited as
`account.encryption` with `from` and `to`.

### Shared accounts

An owner can let another user read an account: search, read and download its
mail. Managing, syncing and removing it stay with the owner; for the shared
user every `/api/accounts/{name}` route answers `404` (purges `403`, as for
every non-admin) and `POST /api/sync` queues none of the owner's accounts. A
`read` key reaches shared accounts like its owner's session; a `sync` key
none.

| Endpoint | Description |
|---|---|
| `PUT /api/accounts/{name}/shares/{user}` | Share an own account with a user of the caller's [customer group](../guide/users.md#customer-groups). `204`; sharing again changes nothing and writes no entry. `400` for the owner, `404` for an unknown account (also another user's account, for admins too), and `404 "no such user in your group"` for a name that is no user of the caller's group, the same for an unknown name and for a user of another group; `409` for an smtp account (its envelopes stay with the owner), a removed account, or an account changed meanwhile. Sessions only. Audited as `account.share`. |
| `DELETE /api/accounts/{name}/shares/{user}` | End the share: the user's next request no longer sees the account. `204`; `404 "the account is not shared with this user"` without such a share, whether a user of that name exists or not. Also for removed accounts. Sessions only. Audited as `account.unshare`. |

Reads of shared mail are recorded with `via_owners` and `via_accounts`, which
put them into the owner's Log; lists, further pages and conversations that
reach a shared account are recorded as well (`message.list`, `message.page`,
`message.conversation`). See [Audit log](../guide/audit-log.md#shared-accounts).

### Access by address

The owner of an smtp (journal) account lets users of their
[customer group](../guide/users.md#customer-groups) read the journal mail of
given addresses (see [Users](../guide/users.md#access-by-address) and
[Security](./security.md#access-by-address)). An entry has a `user`, an
`address` and a period: `from` and `until` are days (`YYYY-MM-DD`, `format:
date`) in UTC, `until` is the last day, included, or `null` for an open end.
An entry opens the messages received from `from` 00:00 UTC up to the end of
`until` (UTC). Addresses are printable ASCII with exactly one `@`, compared
whole and without regard to case; they are stored in lower case. All
endpoints need a session: API keys and devices get `403`.

| Endpoint | Description |
|---|---|
| `POST /api/accounts/{name}/address-access` | Give access: `{"user": "jo", "address": "jo@example.com", "from": "2026-03-01", "until": null}`, only by the owner of the smtp account. `201` with the entry `{"id", "user", "address", "from", "until", "shared", "source"}`; `shared` is `true` when another user holds the address in an overlapping period. `400` for an invalid address, an invalid day (also an instant such as `2026-03-01T00:00:00Z`) or `until` before `from`; `404` for an unknown account (also another user's, for admins too) and `404 "no such user in your group"` for an unknown name and a user of another group alike; `409` with a `code`: `not_smtp`, `removed` (a removed account gives no new access), `owner`, `auditor`, `receiving` (an address the journal copies are delivered to, or a generated journal address), `overlap` (the user holds the address in an overlapping period), `limit` (at most 100 entries per user and account and 10,000 per account), `changed` (the account changed meanwhile). Audited as `account.access_add`. |
| `PATCH /api/address-access/{id}` | Change the period: `{"from": "2026-03-01", "until": "2026-06-30"}`, only by the account's owner. `200` with the entry. `400` as above, `404` for an entry of another owner's account (admins too), `409` `overlap`, or `widen` on a removed account, whose periods can only be narrowed (a later first day, an earlier last day, an open end closed). An unchanged period writes no entry. Audited as `account.access_change`. |
| `DELETE /api/address-access/{id}` | Remove an entry (`204`): the account's owner or an admin, also on a removed account; `404` otherwise. The user's next request no longer sees its mail. Audited as `account.access_remove` with `reason` `owner` or `admin`. |
| `GET /api/users/{name}/address-access` | Admins: the entries the user holds as reader, `[{"id", "account", "address", "from", "until", "source"}]`, with the account as `owner/name`. |

`GET /api/accounts` gives each own smtp account `addressAccess`, its entries
as above, and, while the background job gives older envelopes their address
keys, `addressKeysLeft`: an estimate of the envelopes still without keys,
whose messages are not opened by an address yet. It is absent once the job
is done and is an estimate only: `0` does not mean that every envelope has
keys, as a sealed envelope that does not open gets none (`./archivum verify`
reports those). An account the user reads by address is in `shared` with
`byAddress: true` and `addresses` (`[{"address", "from", "until",
"shared"}]`, the user's own entries), with only its folder `JOURNAL`,
whose count is that of the messages the entries open, and without sync
times. The message endpoints work as for
[shared accounts](#shared-accounts), limited to the messages of those
addresses and periods; a message's locations never include an envelope.
Reads are recorded like reads of shared mail, with `address: true` in
`via_accounts`.

### Tags and notes

A user's own tags and one note on each message, for apps that show them. The
server gives them to nobody else, and only on messages the user can read,
also through a share or [by address](#access-by-address); a message of an
[offline copy](#offline-copies) names the present state as `annotation`. See
[Tags and notes](../guide/users.md#tags-and-notes) for what a user is told.

| Caller | Answer |
|---|---|
| Device or API key with `annotate` | allowed |
| Device or key without it | `403` with `scope: annotate` |
| Web session, also an admin's | `403` `{"error": "only with an API key or a device token"}` |
| Auditor | `403` |
| Locked user; password to change; 2FA to set up | `401`; `403`, as for every key and device |

A device that was signed in without `annotate` gets it with a new sign-in.

**`GET /api/annotations`**

- `?sha256=…` up to 50 times, or without it a walk over all own entries with
  `after`.
- `{"annotations": [{"sha256", "version", "tags", "note", "noteVersion",
  "changedAt"}], "unreadable": [], "after"}`. `note` and `noteVersion` are
  `null` without a note. `version` is the value that the offline copy has as
  `annotation`.
- A page ends at 200 entries or 1 MiB of content. It can be shorter or empty
  with a non-null `after`, because invisible entries are left out.
- Hashes without an entry, or not visible, are simply missing. An entry whose
  sealed value does not open (damaged) is named in `unreadable` instead, so
  that a device keeps the copy it has.

**`POST /api/annotations`**

```json
{"changes": [{"sha256": "…", "addTags": ["invoice"], "removeTags": ["open"],
              "note": {"text": "call back", "base": "uuid or null"}}]}
```

- Up to 100 changes, each hash once, body up to 1 MiB.
- `note` missing: the note is not touched. `text` empty: delete the note.
  `base`: the `noteVersion` the user's edit started from, `null` for "there
  was none". Send `noteVersion` back exactly as received; another spelling of
  the same value, such as capital letters, is `400`.
- The server turns line ends (CRLF, CR) into LF and removes white space
  (Unicode `White_Space`) at the start and end of a note; `current` shows the
  stored form.
- The body is UTF-8. Bytes that are not, and half a character written as an
  escape (`\ud800` without its other half), are `400`.
- A malformed request, a tag that breaks the rules of [Limits](#limits), or
  the same tag in both lists is `400` and changes nothing. A client checks
  tags when they are typed.

The answer, `{"results": […]}`, has one result per change, in order:

| Field | Meaning |
|---|---|
| `sha256`, `result` | `done`, `not_found`, or `unreadable` (a damaged entry; nothing changed) |
| `tagsNotAdded` | the tags of `addTags` that a limit kept out; empty otherwise |
| `note` | only if the change had one: `ok`, `conflict` or `limit` |
| `limits` | which limits were reached: `tags_per_message`, `note_size`, `messages`, `total_size` |
| `current` | the state after the request; `null` without an entry |

`not_found` is the answer for every message the user cannot read, also an
unknown one.

**The parts of a change stand on their own.** The server first removes tags,
then adds tags one by one in the order sent, then handles the note. A part
that a limit or a conflict refuses does not hold up the others. The totals are
checked only for a part that makes the entry larger, so removing a tag,
deleting a note and shortening a note always pass.

All changes of a request are one transaction. A request that changed something
is recorded as `annotation.change`; if the entry cannot be written, nothing
changes and the answer is `503`. Reading is not recorded.

#### Conflict rule

**Tags.** Each tag is on or off. The server applies "add" and "remove" in the
order of arrival. Changes to different tags never collide. For the same tag
the change that arrives last counts.

**Note.** Compare and set:

1. The present text already equals the sent text (or both are empty): `ok`,
   nothing changes.
2. `base` equals the present `noteVersion` (or both are `null`): the note is
   written and gets a new `noteVersion`, or `limit` if it is too long or a
   total is reached.
3. Anything else: `conflict`. Nothing is written; the answer has the present
   text and version.

**What the client does on `conflict`:**

| Present on the server | Waiting on the device | The device sends |
|---|---|---|
| Text A | Text B | A, an empty line, B, with the present version as `base` |
| Text A, in which B already stands **as a whole block** | Text B | nothing; the device takes A |
| no note | Text B | B with `base: null` |
| Text A | deletion | nothing: a changed text wins over a deletion |

*B stands in A as a whole block* means: with an empty line or the start of A
before it, and an empty line or the end of A after it. In code:
`"\n\n"+A+"\n\n"` contains `"\n\n"+B+"\n\n"`. A part of a sentence never
counts. The device first brings its own text into the server's form (line ends
and white space, see above) and only then compares, joins and counts;
otherwise `paid` with a blank at the end would be added a second time.

| Before | First to arrive | Second to arrive | Result |
|---|---|---|---|
| no note | `not paid yet` | `paid` | both, one below the other |
| `Invoice open` | `Invoice open, unpaid` | `paid` | both, one below the other |
| no note | `a`, empty line, `paid` | `paid` | the first text; `paid` stands in it as a block |

After another `conflict` the device joins only its own text with the new
present text, not the text it had joined before.

**What the client does over a limit:**

| Case | The device |
|---|---|
| `tagsNotAdded` is not empty | keeps these tags, marked as not saved |
| `note` is `limit`, or the joined text of a conflict is over 16 KiB (the client counts before it sends) | shows the server's note and keeps the user's own text next to it, marked as not saved |

In both cases the app tells the user which limit it was. It does not send the
marked part again on its own; the user shortens it, tries again or discards
it. A marked text is sent with the `base` its user's edit started from, never
with that of a joined text, so it overwrites nothing. It ends with the user's
access to the message, and the app says so.

**Order on the device:** send waiting changes, then read the feed, one request
at a time.

- A waiting change keeps the `base` the user's edit started from; the feed
  never moves it. Waiting tag changes are shown on top of the server's state.
  For each tag only the last waiting change is sent.
- **A request that was sent stays as it is until it is answered**, also over a
  restart of the app. An edit made meanwhile waits behind it. After `conflict`
  or `limit` it takes the place of the older text of this device, in the
  tables above.

**What a later edit replaces.** A joined text has two parts, the other text
and the device's own. The device stores them apart until the user has opened
the joined text. What counts is what the user had on the screen when typing,
not when the answer came:

| The edit was made on | The device sends |
|---|---|
| the text that was sent, the other part included | the edit; `base` is the `noteVersion` of the answer |
| the joined text, opened before it was sent | the edit alone; `base` is the `noteVersion` the text was joined with |
| the own part alone, in an editor opened before the join | the other part, an empty line, the edit; `base` is the `noteVersion` of the joined text, or, if that is not sent yet, the one it was joined with. If the edit is empty or stands in the other part as a whole block: the other part alone |
| any older text | the edit with the `base` of that older text; if the note has changed since, this gives `conflict` and both texts stay |

This holds during the request, after a lost answer, and after the answer in an
editor still open. Example: the note is `sent to Eva`. Device A sends it
joined with its own `not paid yet`; the answer is lost. The user, who sees only
the own text, changes it to `call Anna`. A repeats the joined text (`ok`), then
sends `sent to Eva`, an empty line, `call Anna`.

`429` and `503` change nothing: the changes stay and are sent again after
`Retry-After`.

**Why both devices end in the same state.** The server has one state per
message. After its last waiting change is answered and the feed is read, each
device holds exactly that state as "saved". A marked part is visible as such on
its one device until the user decides. Every `conflict` leads to a new write on
the present version, a marked part, or dropping a deletion or a text already
there, so the exchange ends.

**What the rule gives up:**

1. the earlier of two opposite changes to the same tag;
2. a deletion against a changed text;
3. a waiting change to a message the user can no longer see: `not_found`; the
   device drops it and tells the user;
4. what goes over a limit is not saved until the user acts (above);
5. after a restore, changes confirmed since the backup;
6. changes waiting on a device whose offline copy is deleted, for example
   after a revocation.

**Retries.** The client repeats a request whose answer was lost, unchanged. If
another device changed the same note or tag in between, the repeat counts as a
new arrival: the tag is set again, a text can stand in the note in two
versions, or a note just deleted comes back. No text is lost, so there is no
table of request IDs.

**With an offline copy.** The client fetches the entry when `annotation`
differs from its own, drops it on `null`, and drops it with the last location
of the message. On `410` the walk names every value; waiting changes and marked
parts survive, and the waiting ones are sent first. A client that starts to use
`annotation` takes a new cursor and walks once. Messages seen only through a
share or by address, and those of an account that must not be copied, are never
in the feed: their tags and notes are read and written online and not kept on
the device.

#### Limits

| What | Limit | Over it |
|---|---|---|
| Note | 16 KiB of UTF-8 | `limit` for the note |
| Tag | 1 to 64 characters; NFC, trimmed, no control characters; upper and lower case differ | `400` |
| Tags per message | 32 | `tagsNotAdded` |
| Per user | 50,000 messages, 32 MiB of tags and notes | `limit`, `tagsNotAdded` |
| Per write request | 100 changes, 1 MiB | `400`, `413` |
| Write requests | 60 per user and minute, over all devices and keys | `429` `too many changes` with `Retry-After` |
| Changed messages | 50,000 per user in 24 hours | `429` `too many changes` with `Retry-After`; the change stays on the device and is sent later, it is not marked |
| At the same time | one write request per user | `429` `another change of your tags and notes is running` with `Retry-After: 1` |

The two rates are counted in the web server's memory and start again with it,
as the 600 requests per token and minute, which apply as well. A request
without an effect does not count as a change. A write request runs until its
answer is sent. An answer that is not sent within 30 seconds is cut off, and
the client repeats the request as after any lost answer. While the archive creates or
retires a content key, and while its content key is not open on the server, a
change gets `503` `tags and notes cannot be changed right now` with
`Retry-After: 5`.

### Auditors

An auditor (a tax advisor or tax auditor) is a user an admin creates with
`"auditor": true` (or `./archivum user add NAME --auditor`). An owner grants an
auditor of their own [customer group](../guide/users.md#customer-groups) read
access to some of their accounts: all or some folders, an optional message
period (`[periodFrom, periodUntil)` on the message date; either bound may be
`null`; a `periodUntil` alone gives access to all mail before it, which the
web UI's grant dialog refuses, pklnx/archivum#213) and a validity
window (`startsAt`, default now, to `endsAt`, at most 365 days after the
start or after the latest extension). smtp
(journal) accounts cannot be granted. See [Security](./security.md#login) for
the guarantees.

An auditor's session may only call the endpoints marked `x-auditor: true` in
the [OpenAPI description](./openapi.md): the login endpoints, the own password,
language, 2FA setup and passkeys, `GET /api/status` (an empty own view),
`GET /api/accounts`, the `GET /api/messages` endpoints, `GET /api/audit` (the
own entries) and `GET /api/auditor-grants`. Every other endpoint answers
`403 {"error": "not available to auditors"}` and writes `auditor.denied`.
Auditors hold no API keys and must use 2FA, which they cannot switch off.
Every request of an auditor that reads archive data is recorded and fails closed (`503`) when its entry cannot be written. Every refused one is recorded as `auditor.denied` with a `reason` (`not_allowed`, `password_change_required`, `two_factor_required`, `grant_selection_required`, `admin_only`), best effort: it stays refused either way. Both go into the grant owner's Log (reads of the auditor's own session, status, Log and grants are not);
see [Audit log](../guide/audit-log.md#auditors).

- **Login:** without an active grant the login answers `403`. With one, the
  session is bound to it. With several, `GET /api/session` has
  `"grantSelectionRequired": true` and `grants` (`[{"id", "label", "owner",
  "periodFrom", "periodUntil", "startsAt", "endsAt"}]`). Once the own
  password and 2FA are set up, every endpoint but `PUT /api/session/grant`
  answers `403` with `"grantSelectionRequired": true`; before that, only the
  setup steps work, as for every user, and need no grant. `user.auditor` is `true` and `grant` the
  bound grant. The session ends with the grant at the latest.
- **Reading:** `GET /api/accounts` answers `{"accounts": [], "shared":
  [{"key", "name", "owner", "kind", "removed", "folders": [{"name",
  "delimiter"}], "encryption"}], "manage": false}`: the grant's accounts with the granted
  folders and their content encryption (`off`, `enabling`, `on`,
  `disabling`; search finds only words and word beginnings in an encrypted
  account), without counts, sync state or times (audited as `account.list`).
  The message endpoints work as for [shared accounts](#shared-accounts)
  (`account=owner/name`), limited to the granted folders and period; any
  other message answers `404`. A removed account stays in its grants until
  it is purged, so its mail inside the period stays readable until then.

| Endpoint | Description |
|---|---|
| `PUT /api/session/grant` | An auditor picks the grant the session reads through: `{"id": 7}`. Answers like `GET /api/session`. `404 "no such grant"` for any ID that is not one of the auditor's active grants, and for a caller who is no auditor. An auditor may switch at any time. Audited as `auditor.select`. |
| `GET /api/auditor-grants` | `{"grants": [{"id", "owner", "auditor", "label", "periodFrom", "periodUntil", "startsAt", "endsAt", "createdAt", "revokedAt", "revokeReason", "state", "accounts": [{"name", "folders"}]}]}`, newest first, with ended grants. For an owner (also an admin) their own grants; `auditor` is `null` once the auditor left the owner's group or was removed (`revokeReason` `group_change` or `user_removed`). For an auditor their grants of owners in their current group; an ended grant lists no accounts. `state` is `active`, `scheduled`, `expired`, `revoked` or `suspended` (the owner or the auditor is locked; unlocking restores it). `folders` is `null` for all folders. `revokeReason`: `owner`, `operator`, `group_change`, `account_move`, `account_purge` or `user_removed`. |
| `POST /api/auditor-grants` | Create a grant: `{"auditor": "stb-meier", "label": "Betriebsprüfung 2023–2025", "accounts": [{"name": "office", "folders": ["INBOX"]}, {"name": "invoices"}], "periodFrom": "2023-01-01T00:00:00+01:00", "periodUntil": "2026-01-01T00:00:00+01:00", "endsAt": "…", "currentPassword": "…", "code": "…"}`. `folders` missing or `null` grants all folders, also later ones; `code` only with 2FA on. Answers `201` with the grant. `401` for a wrong password or code (counts like a failed login), `404 "no such auditor in your group"` for a name that is no auditor of the owner's group (the same for an unknown name, a member and a user of another group), `404 "no such account"` for a name that is not an own account, `400` for an unknown folder or an invalid label, period or window, `409` for an smtp account, or with `code: credentials_changed` when the owner's password, 2FA or passkeys were changed meanwhile. The scope cannot be changed later. Sessions only. Audited as `auditor.grant`. |
| `GET /api/auditor-grants/{id}` | One own grant. `404 "no such grant"` for an unknown ID and another owner's alike. |
| `PATCH /api/auditor-grants/{id}` | Extend an own grant: `{"endsAt": "…", "currentPassword": "…", "code": "…"}`, later than the current end and at most 365 days from now. `409` for a revoked grant, or with `code: credentials_changed` when the owner's password, 2FA or passkeys were changed meanwhile. Audited as `auditor.extend`. |
| `DELETE /api/auditor-grants/{id}` | Revoke a grant (`204`): an owner their own, an admin any. The auditor's sessions on it end at once; a revocation is final (`409` the second time). Audited as `auditor.revoke`. |

### Fills

A fill copies an IMAP mailbox into an smtp account's folder `JOURNAL`: once,
the mail from before
[journaling](../guide/journaling.md#bring-in-the-mail-from-before-journaling)
started, or on a schedule, what arrives in the mailbox later and never
passed the journal ([recurring fill](../guide/journaling.md#keep-importing-recurring-fill)).
These endpoints need a session (not an API key), only work on the
user's own smtp accounts (`409` on other kinds) and answer `503` without
`ARCHIVUM_SECRET_KEY`.

| Endpoint | Description |
|---|---|
| `POST /api/accounts/{name}/fills/folders` | The folders of the IMAP mailbox, before a fill: body `{"host", "port", "tls", "username", "password"}`. Answers `{"folders": [{"name", "specialUse", "selected"}], "suggestedExclusions": [...]}` with the folders the server marks as trash or spam. `422` when the login fails. |
| `POST /api/accounts/{name}/fills` | Start a fill. The login is checked first (`422`). Answers `202` with `{"id"}`; the web server runs it in the background, one fill at a time. `409` when a fill of the account runs or folders need confirming (as for `POST /api/accounts`: `suggestedExclusions`, then again with `"confirmFolders": true`). Also for a disabled account. |
| `PATCH /api/accounts/{name}/fills/{id}` | Change a fill. `{"keepRunning": true, "password", "interval", "confirmFolders"}` switches a fill that ended on (its first run scans its IMAP folders again and copies what the cut-off left out): the password is required and checked first (`422`), trash and spam folders it has not copied need `confirmFolders` (`409` with `suggestedExclusions`), and it answers `202` with `{"id"}` and queues the first run. `{"keepRunning": false}` stops a recurring fill, like `cancel`. `{"interval": "12h"}` alone changes the interval of a fill that keeps running (`204`; `400` below `ARCHIVUM_SYNC_INTERVAL_MIN`). `409` while the fill runs, when it already keeps running (or, to stop it or change the interval, does not). A password only goes with `"keepRunning": true`: to give a recurring fill a new one, stop it and resume it. |
| `POST /api/accounts/{name}/fills/{id}/resume` | Continue a fill that failed, partly failed or was cancelled, with `{"password"}` (checked first, `422`). A stopped recurring fill keeps running again. `202`; `409` when it runs, ended well or keeps running. |
| `POST /api/accounts/{name}/fills/{id}/cancel` | Stop a running fill after its current batch, or a recurring fill, and wipe its password. `204`; `409` when it neither runs nor keeps running. What it copied stays. |

Body of `POST /api/accounts/{name}/fills`:

```json
{
  "host": "imap.example.com",
  "port": 993,
  "tls": "tls",
  "username": "alice@example.com",
  "password": "…",
  "excludedFolders": ["Spam"],
  "before": "2026-10-01T00:00:00Z",
  "confirmFolders": true
}
```

or, for a recurring fill, `"keepRunning": true` and `"interval": "12h"`
instead of `before`.

`port` defaults to 993 with `tls`, else 143; `tls` to `tls`. `includedFolders`
limits the fill to these folders. Every IMAP folder goes into `JOURNAL`; a
message filed in several folders is stored once. `folderPrefix` is no longer
supported: a non-empty value is answered `400`. `before` is the cut-off,
by default now: a message is copied when its INTERNALDATE is before the
cut-off plus one hour, unless the account received the same message over
SMTP: the same Message-ID, Date, From and Subject (see
[Journaling](../guide/journaling.md#bring-in-the-mail-from-before-journaling)).
The password is kept, encrypted, only while the fill
runs.

With `"keepRunning": true` the fill is recurring and has no cut-off (`before`
together with it is `400`): a message is copied once its INTERNALDATE is two
hours old, unless the account received it over SMTP. `interval` is
`default` (the server's `ARCHIVUM_SYNC_INTERVAL`) or a duration of whole
minutes from `5m` to `720h`, not below `ARCHIVUM_SYNC_INTERVAL_MIN`. The
web server runs it every interval, counted from the start of its last run,
but not in the first 70 minutes after the server started. Its password is
kept until it is stopped.

While a fill waits or runs, the account's `sync.state` is `queued` or
`running`. `fills` in `GET /api/accounts` lists the account's recurring fills
(also stopped ones) and its latest fill, newest first; `fill` is the latest
one. Neither carries a password:

```json
{
  "id": 3,
  "status": "running",
  "host": "imap.example.com",
  "port": 993,
  "tls": "tls",
  "username": "alice@example.com",
  "includedFolders": [],
  "excludedFolders": ["Spam"],
  "folderPrefix": "",
  "before": "2026-10-13T08:00:00Z",
  "keepRunning": false,
  "recurringSince": null,
  "runStartedAt": null,
  "interval": null,
  "every": null,
  "nextAt": null,
  "health": null,
  "unconfirmedFolders": [],
  "error": "",
  "createdAt": "2026-10-13T08:00:00Z",
  "finishedAt": null,
  "folders": [
    {"source": "INBOX", "folder": "JOURNAL", "done": true, "error": "",
     "scanned": 1200, "imported": 1150, "new": 1150, "afterCutoff": 12, "journaled": 38, "present": 0, "deleted": 0,
     "waiting": 0}
  ]
}
```

`status` is `running`, `ok`, `partial` (some folders failed; see their
`error`), `failed` or `cancelled`. `folders` lists the folders started so far:
`source` is the IMAP folder, `folder` the archive folder, `JOURNAL`. Fills
started before fills wrote into `JOURNAL` have a `folderPrefix` and write
into `PREFIX/<IMAP folder>`; for newer fills it is empty.
The counters: `scanned` headers read, `imported` messages copied (`new` of
them new to the account: not held before in any of its folders, even if the
archive held the same bytes from another account), `afterCutoff` left to journaling, `journaled`
skipped because the account received them over SMTP, `present` already in
`JOURNAL` (a resumed fill, or a message in several IMAP folders), `deleted`
deleted by retention before.

A recurring fill has `keepRunning` true until it is stopped,
`recurringSince` (when it became recurring), `runStartedAt` (the start of the
current or last run), `interval` (its own: `default` or a duration such as
`12h0m0s`), `every` (the effective interval) and `nextAt` (the next run; in
the past when due, the end of the 70 minutes while a run waits after the
server's start). `every` and `nextAt` are `null` once it is stopped or when
the schedule is off. Its `status`, `error` and counters are those of the
current or last run, and `waiting` counts messages younger than two hours
that the next run copies. `health` is
`{"state", "failureStreak", "failingSince", "lastSuccessAt"}` like an
account's [sync state](#sync-state), `null` for other fills.
`unconfirmedFolders` are trash and spam folders that appeared after the fill
started; its runs skip them. A stopped recurring fill is `cancelled`.

### Sync state

Each account in `GET /api/accounts` has a `sync` object:

```json
{
  "state": "running",
  "lastRun": {
    "startedAt": "2026-10-06T08:29:16Z",
    "finishedAt": null,
    "status": "running",
    "fetched": 120,
    "new": 87,
    "reconciledFolders": 0,
    "gone": 0,
    "back": 0,
    "flagsChanged": 0
  },
  "failureStreak": 0,
  "failingSince": null,
  "health": "ok"
}
```

`lastRun.new` counts the messages new to the account: not held before in
any of its folders, even if the archive held the same bytes from another
account. Runs before 1.5.3 keep the figure they recorded.

`state` is `idle`, `queued` or `running` (also when the command line syncs
the account). `queued` covers a sync or fill of the web server from the
request until its run has finished, whenever it does not hold the
account's sync lock: in the queue, taken from it and about to take the
lock, or waiting for the blob lock (during a verify or a deletion). So
after a `202` from the sync endpoint the account does not show `idle`
again until the new run has finished; right after the run, `queued` can
briefly follow `running`. A sync of the command line that waits for the
blob lock shows `idle`. `status` of the last run is `running`, `ok`,
`partial` or `failed`, with `error` set for the latter two.
`failureStreak` counts the failed syncs in a row, `partial` ones with a
folder that keeps failing included, and `failingSince` is when the first of
them started (`null` without a streak). `health` is
`failing` when the last `alertAfter` syncs failed, `stale` when no sync
succeeded within two of the account's sync intervals (at least one plus an
hour; never while it is running or queued, a running sync counts from its
start and one the server has taken from the queue from then), else `ok`;
disabled accounts and accounts the schedule does not sync are always `ok`. See
[Syncing](../guide/syncing.md#alerts). `syncEvery` is how often the schedule
syncs the account after the default and the floor (`1h0m0s`), `null` when it
does not (not on the schedule, schedule off, removed, import or smtp);
`nextAt` is when it syncs next, in the past while it waits for its turn, and
`null` without `syncEvery` or when the account is disabled.
`reconciledFolders` counts the folders the run compared with the server;
`gone`, `back` and `flagsChanged` count the locations it marked as gone,
found again, and gave new flags.

Each account also has `syncInterval`, its own sync interval: `default`
(the server's), `manual` (not on the schedule) or a Go duration such as
`30m0s`; always `default` for import and smtp accounts. Each account also
has `goneMessages`, the number of its messages whose
locations in this account are all gone from the server, and
`lastReconciledAt`, the latest reconcile of any of its folders (`null` if
never). Each folder has `lastReconciledAt` too.

The response also has `manage` (see above), `syncInterval`, the server's
`ARCHIVUM_SYNC_INTERVAL` (the default for accounts without their own) as
a Go duration such as `6h0m0s`, or empty when the schedule is off,
`syncIntervalMin`, the floor for every account (`5m0s`; empty when the
server cannot sync), `reconcileInterval`
(`24h0m0s`, or empty when folders are only reconciled on request), and
`alertAfter`
(`ARCHIVUM_ALERT_AFTER_FAILURES`). For admins it also has
`otherFailing`: how many accounts of other users are failing, as a number
only, and `notifyEmailBounced: true` while a mail relay has refused the
admin's own address for [alert mail](../guide/email-alerts.md) (left out
otherwise).

## Sync

| Endpoint | Description |
|---|---|
| `POST /api/accounts/{name}/sync` | Queue a sync of one account, also a disabled one. Answers `202`. With the body `{"reconcile": true}` the sync also reconciles every folder not reconciled in the last 5 minutes. A sync already waiting is upgraded, not queued twice. `409` for import and removed accounts. |
| `POST /api/sync` | Queue all enabled IMAP accounts. Answers `202` with `{"queued": n}`. |
| `GET /api/usage` | Storage usage, with a session only; auditors get `403`. Admins get `{"instance", "groups", "ungrouped", "accounts", "computedAt"}`: `instance` has `messages` and `bytes` (exact), `quotaBytes` (`null` without a quota), `warnPercent`, `overflowPercent`, `minFreeDiskBytes` (the disk reserve), `state` (`ok`, `warn`, `full`, `overflow`, `disk_low`) and `stateSince`, `disk` (`{"freeBytes", "totalBytes"}`, `null` when it could not be measured), `databaseBytes` and `relations` (bytes by table at the last count), `lastBackupAt` (within 30 days) and `encryption`; each of `groups` has `id`, `name`, `messages`, `bytes`, `quotaBytes`, `state` and `stateSince`; `ungrouped` has `messages` and `bytes` of the accounts without an owner; each of `accounts` has `id`, `name`, `kind`, `removed`, `owner`, `groupId`, `own` (the caller's), `messages`, `bytes`, `exclusiveBytes` (bytes no other account holds) and `counted` (`false` before the first count that saw it). `computedAt` is the last count of accounts and groups, `null` before the first. Everyone else gets `{"state", "accounts": [{"name", "messages", "bytes"}]}`: their own accounts at the last count (`null` before it) and `state`, `ok`, `full` (syncs and imports of their group pause) or `overflow` (its journal mail is deferred too), the same whichever limit was reached, so it tells nothing about other groups. See [Storage and quotas](../guide/operations.md#storage-and-quotas). |
| `POST /api/usage/refresh` | Admins only: count the accounts and groups again now, as the hourly count does; answers `202`. `computedAt` of `GET /api/usage` changes once it ran. |
| `GET /api/metrics` | Admins only, with a session or a `metrics` key: the instance's figures in the Prometheus text format 0.0.4 (`text/plain; version=0.0.4`), IDs and counts only, cached for 15 seconds. `403` for other users and for `read` and `sync` keys. The metrics are listed in [Metrics](../guide/operations.md#metrics). |
| `GET /api/status` | Messages per account with its `kind`, the last sync or import, `failureStreak`, `health` and `goneMessages`, like `./archivum status`. For admins also `jobs`: the [background job](../guide/operations.md#background-jobs) queue per kind with work that is not done, `[{"kind":"attachment_text","queued":12,"retrying":0,"running":1,"failed":2,"oldestDueSeconds":180,"oldestNewSeconds":180}]` (`oldestNewSeconds` for jobs of new mail); other users do not get it, since it covers every user's mail. Admins also get `storageSplit`, the [storage split](../guide/operations.md#storage-after-the-split)'s progress (`null` before its first run; `startedAt`, `finishedAt`, `rowsTotal`, `rowsExamined`, `copies`, `bytesWritten`, `skipped`, `deferred`), and `separations`, the separations that have not finished (`account`, `owner`, `group`, `startedAt`, `examined`, `moves`, `copies`, `skipped`). |

## Health checks

These need no login and no `/api/` prefix. Like every request, they need an
allowed `Host`.

| Endpoint | Description |
|---|---|
| `GET /healthz` | `200 ok` while the server runs. |
| `GET /healthz/jobs` | `200 {"status":"ok"}`, or `503` with `{"status":"degraded","stale":["attachment_text"]}` (job kinds whose work for new mail has been due for more than 30 minutes; no counts) or `{"status":"unavailable"}`. Backfills and failed jobs do not count. Cached for 15 seconds. See [/healthz/jobs](../guide/operations.md#healthz-jobs). |
| `GET /healthz/sync` | `200 {"status":"ok"}`, or `503` with `{"status":"degraded","failing":[…],"stale":[…]}` (account IDs only; a failing or stale recurring fill lists its smtp account) or `{"status":"unavailable"}`. Cached for 15 seconds. See [Monitoring and alerts](../guide/operations.md#healthz-sync). |
