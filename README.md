# whatsapp-mcp-docker

A single-container WhatsApp [Model Context Protocol](https://modelcontextprotocol.io)
server. Pull the image, run it, and your AI agent (Claude Code, or any
MCP-speaking client) can pair your phone and then read and send WhatsApp
messages on your behalf — all through MCP.

Built on [`whatsmeow`](https://github.com/tulir/whatsmeow). Everything —
MCP transport, pairing, session persistence — runs in **one Go process**
inside **one Docker image**. No sidecars, no compose bundle, no second
language runtime.

Today the server ships **35 MCP tools**: cache-backed read tools for
chats and messages, plus `send_message`, `send_file` (image, video,
audio, document, sticker), `send_audio_message` (voice notes),
`send_reaction`, polls (`send_poll` / `vote_poll` / `get_poll_results`),
`download_media`, contact / group lookups, `resolve_jid` (any recipient →
readable identity), `cache_sync` / `cache_sync_status`, the `ping` health
check, the native `pairing_start` / `pairing_complete` tools that let
an agent drive the link flow over MCP itself, and `session_close`, which
lets a tenant unlink and delete its own session. A further set of tools
mutates account-visible state — the `About` text, online and per-chat
typing presence, disappearing-message timers, and read receipts — so an
agent can look like a real participant rather than a silent reader. The
full coverage matrix — including whatsmeow capabilities not yet exposed —
lives in [SUPPORTED.md](SUPPORTED.md).

> ⚠️ **Unofficial.** This project uses `whatsmeow`, an unofficial
> reimplementation of the WhatsApp protocol. Use at your own risk;
> WhatsApp may rate-limit or ban accounts that misuse automation.

## Demo

<!-- Demo video -->
https://github.com/user-attachments/assets/5a947d64-8d06-4a6c-a760-3a785398a84e

---

## Quick start

You need: Docker, a phone with WhatsApp, and Claude Code.

One container hosts **many WhatsApp sessions** — one per linked phone. Each
session has its own whatsmeow identity, chat cache and media store, and is
selected by its own bearer token; a token only ever reaches its own session.

Just you and one phone? [Personal mode](#personal-mode) needs a single
token. Otherwise every request carries two credentials:

- `X-Gateway-Key: <GATEWAY_KEY>` — one per deployment, mandatory in HTTP
  mode. It is what lets a request in at all.
- `Authorization: Bearer <session token>` — one per tenant, **chosen by the
  client**. The first `POST /mcp` with a token the server has never seen
  creates an empty, unpaired session for it. There is no provisioning call.

This is the shape an auth gateway such as Overslash expects: it holds the
gateway key, mints a random token per tenant and never talks to an admin API.

### 1. Run the container

```bash
mkdir -p ~/whatsapp-mcp
( umask 077 && openssl rand -hex 32 > ~/whatsapp-mcp/.gateway_key )

docker run -d \
  --name whatsapp-mcp \
  --restart unless-stopped \
  -p 8081:8081 \
  -v whatsapp-mcp-data:/data \
  -e GATEWAY_KEY="$(cat ~/whatsapp-mcp/.gateway_key)" \
  docker.io/angelmanuel/whatsapp-mcp:latest
```

`8081` carries everything: the MCP transport at `/mcp`, the media byte
routes at `/media`, `/healthz` and the optional [operator API](#operator-api). There is no
second port. Without `GATEWAY_KEY` (at least 32 characters) or
`AUTH_TOKEN` the server refuses to start.

### 2. Mint a session token

```bash
( umask 077 && openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > ~/whatsapp-mcp/.me_token )
```

Any string of 32–512 characters from `A-Z a-z 0-9 - . _ ~` that looks
random works (e.g. 32 random bytes, base64url). Keep it secret: it *is* the
session. The server stores only its SHA-256.

### 3. Configure the MCP in Claude Code

```bash
claude mcp add --transport http whatsapp http://localhost:8081/mcp \
  --header "X-Gateway-Key: $(cat ~/whatsapp-mcp/.gateway_key)" \
  --header "Authorization: Bearer $(cat ~/whatsapp-mcp/.me_token)" \
  --scope user
```

Restart Claude Code, run `/mcp`, and `whatsapp` should be listed. Its first
request created your session.

Then **ask Claude to pair the device.** It calls `pairing_start`
through MCP, gets back the QR code, and renders it for you. Scan it in
WhatsApp → Linked devices → **Link a device**. Claude polls
`pairing_complete` until the link succeeds; the session then survives
container restarts (everything lives under `/data/sessions/<id>/`).

For a project-scoped config (committed alongside a repo), use
`--scope project` instead — `claude mcp add` writes to `./.mcp.json`.
Don't commit the secrets; the env-var forms
`Bearer ${WHATSAPP_MCP_AUTH_TOKEN}` and `${WHATSAPP_MCP_GATEWAY_KEY}` in
`.mcp.json` work once you export the variables in the shell that launches
Claude Code.

> 💡 **Claude Desktop?** Claude Desktop only speaks **stdio** MCP, not
> HTTP. Run the container with `-e TRANSPORT=stdio` and wrap it with a
> stdio-bridging launcher (or just use Claude Code, which speaks HTTP
> natively). Stdio serves exactly one session, `STDIO_SESSION`
> (default `default`), with no gateway key, no token and no
> `session_close`.

---

## Sessions

Each session is one linked phone, selected by its bearer token.

**Authentication, in order.** Every route except `/healthz` and the optional
[operator API](#operator-api) first checks `X-Gateway-Key` (constant-time);
only then is the bearer token looked at.

| Request | Gateway key | Bearer token | Result |
|---|---|---|---|
| any route but `/healthz` | missing / wrong | (not looked at) | `401 gateway_key` |
| `/mcp`, `/media`, `/media/<sha256>` | ok | missing | `401 unauthorized` |
| `/mcp`, `/media`, `/media/<sha256>` | ok | too short / long, non-URL-safe, or obviously not random | `401 invalid_token` |
| `POST /mcp` | ok | well-formed, unknown | **creates** an unpaired session, then serves the request; `503 session_limit` if `MAX_SESSIONS` is reached |
| other `/mcp` methods, `/media`, `/media/<sha256>` | ok | well-formed, unknown | `401 unauthorized` (never creates a session) |
| `/mcp`, `/media`, `/media/<sha256>` | ok | known | served by that session; `503 session_unavailable` if it failed to open at startup |
| `/mcp`, `/media`, `/media/<sha256>` | ok | `OPERATOR_KEY` | `401 invalid_token`: the operator key is never a session token |
| `GET /sessions`, `DELETE /sessions/{id}` | (not needed) | `OPERATOR_KEY` | operator API, below; any other bearer is `401 operator_key` |
| `/healthz` | (not needed) | (not needed) | `200` `{"status":"ok"}`; session counts are added for `OPERATOR_KEY` |

Media routes never create sessions: a brand-new session has no media to
serve and cannot send any until it is paired, so creating one there would
only burn `MAX_SESSIONS`. Concurrent first requests with the same new token
create exactly one session.

**Session ids** are internal: `t` followed by 32 hex characters of a
domain-separated SHA-256 of the token
(`sha256("whatsapp-mcp/session-id\0" + token)`). The same token always maps
to the same id — and so to the same `/data/sessions/<id>/` directory and
Postgres schema — and an id reveals nothing of the stored token hash.
Sessions created by 0.8's `POST /sessions` keep their hand-picked ids and
keep working with their tokens.

### Personal mode

For one person and one phone, set `AUTH_TOKEN` instead of `GATEWAY_KEY`. It
is the only credential, sent as an ordinary bearer token:

```bash
docker run -d --name whatsapp-mcp --restart unless-stopped \
  -p 8081:8081 -v whatsapp-mcp-data:/data \
  -e AUTH_TOKEN="$(cat ~/whatsapp-mcp/.auth_token)" \
  docker.io/angelmanuel/whatsapp-mcp:latest

claude mcp add --transport http whatsapp http://localhost:8081/mcp \
  --header "Authorization: Bearer $(cat ~/whatsapp-mcp/.auth_token)" --scope user
```

- Any other token is `401`; no request can create a session.
- The session lives directly in `/data`, as in 0.7 and earlier. It does not
  depend on the token, so you can change `AUTH_TOKEN` without pairing again.
- There is no operator API, `session_close` or idle cleanup.
- `AUTH_TOKEN` together with `GATEWAY_KEY` or `OPERATOR_KEY` is a startup
  error. Sessions created under `GATEWAY_KEY` are not served in this mode.

### Operator API

Off by default. Set `OPERATOR_KEY` (≥ 32 characters, different from
`GATEWAY_KEY`) to list and delete sessions across all tenants. Those two
routes need that key alone, as the bearer token. Without `OPERATOR_KEY` they
do not exist (`404`).

```sh
curl -H "Authorization: Bearer $OPERATOR_KEY" http://localhost:8081/sessions
```

| Request | Response |
|---|---|
| `GET /sessions` | `200` `{"sessions":[{"id","status","created_at","last_active_at"}]}` |
| `DELETE /sessions/{id}` | `200` `{"id","remote_logout"}`. Unlinks the device from the phone (best-effort — needs the session online; `remote_logout:false` means the phone may still list it under Linked devices), then wipes the session's data. The token stops resolving immediately; its next `POST /mcp` creates a fresh session. `404 not_found` for an unknown id. |
| `POST /sessions` | `410 gone`: sessions are implicit since 0.9. |

Errors are JSON `{"error","code"}`.

**Closing a session from the inside.** A tenant closes its own session with
the `session_close` MCP tool (`{"confirm": true}`): the same unlink-and-wipe
as `DELETE /sessions/{id}`, returning `{"closed":true,"remote_logout":…}`.
Afterwards the token is unknown again, so the next request with it creates a
brand-new, unpaired session. The tool is marked destructive
(`destructiveHint`) and works on unpaired sessions too.

**Idle cleanup.** With `SESSION_IDLE_TTL` set (e.g. `720h`), a background
sweeper deletes — exactly like `DELETE /sessions/{id}` — every session idle
for longer than that:

- a session with a linked device (`connected`, `disconnected`,
  `logged_out`) is idle since its last authenticated request;
- a session with no linked device (`unpaired`) is idle since it was
  **created**: polling an empty session does not keep it alive. The one
  exception is a session used in the last 10 minutes, so a pairing in
  progress is never wiped mid-scan;
- a session in `error` (failed to open at startup) is never swept; it may
  hold a pairing a restart would bring back.

Last activity is kept in memory and persisted at most once a minute per
session. The sweep runs at startup and then every `TTL/4` (between 1 minute
and 1 hour). Only the process holding the data-dir lock (and, on Postgres,
the database advisory lock) runs a sweeper, so two containers never sweep
the same sessions.

Session `status` is one of:

| Status | Meaning |
|---|---|
| `unpaired` | No phone linked yet. Pair with `pairing_start` over that session's MCP. |
| `connected` | Linked and the socket is authenticated. |
| `disconnected` | Linked, but the socket is down (reconnecting, or replaced by another client). |
| `logged_out` | The phone or WhatsApp unlinked the device. The token still works; `pairing_start` links a phone again under it. |
| `error` | Registered, but failed to open at startup (see the log). Its token gets `503` until a restart. |

---

## Image variants

Published to Docker Hub on every release tag:

| Tag | Base | Use when |
|---|---|---|
| `angelmanuel/whatsapp-mcp:latest` | distroless/static, non-root, no shell | **Default.** Smallest, hardest to misuse. |
| `angelmanuel/whatsapp-mcp:latest-slim` | `debian:bookworm-slim` + `ffmpeg` + `tini` | You want a shell for triage, or you want `send_audio_message` to accept audio that is not already Ogg/Opus. `ffmpeg` transcodes it; without this variant, non-Opus audio is refused rather than sent unplayable. |

Both are multi-arch (`linux/amd64`, `linux/arm64`). Each release also
publishes immutable `:X.Y.Z` and `:X.Y.Z-slim` tags (no `v` prefix —
Docker tag convention) plus sha256 digests in the GitHub release
notes — **pin by digest in production.**

## Configuration

Most operators only touch these:

| Var | Default | Notes |
|---|---|---|
| `TRANSPORT` | `http` | `http` (many sessions behind `GATEWAY_KEY`) or `stdio` (one session, no keys). |
| `PORT` | `8081` | Serves `/mcp`, `/media` (upload), `/media/<sha256>` (download), `/sessions` and `/healthz`. |
| `DATA_DIR` | `/data` | The only writable volume. Holds `sessions.db` (session ids → token hashes) and `sessions/<id>/`, one directory per session with its `session.db` (whatsmeow identity), `cache.db` (chat/message cache) and `media/` (attachment blobs). |
| `GATEWAY_KEY` | — | **Required with `TRANSPORT=http`**, unless `AUTH_TOKEN` is set; at least 32 characters (`openssl rand -hex 32`). Every request except `/healthz` and the operator API must send it as `X-Gateway-Key`, or gets `401 gateway_key`. Ignored in stdio mode. |
| `GATEWAY_KEY_FILE` | *(unset)* | Path of a file holding the gateway key (one trailing newline is stripped), instead of `GATEWAY_KEY`. Setting both is a startup error. |
| `OPERATOR_KEY` | *(unset)* | Optional, HTTP mode. At least 32 characters and different from `GATEWAY_KEY`. Turns on the [operator API](#operator-api), `GET /sessions` and `DELETE /sessions/{id}`, which needs only `Authorization: Bearer <OPERATOR_KEY>`, and shows `/healthz` session counts to that bearer. Unset: no operator API and no counts. |
| `OPERATOR_KEY_FILE` | *(unset)* | Path of a file holding the operator key, instead of `OPERATOR_KEY`. Setting both is a startup error. |
| `SESSION_IDLE_TTL` | *(unset)* | Go duration (e.g. `720h`), at least `1h`. Sessions idle this long are logged out and deleted; see [Sessions](#sessions) for what "idle" means. Unset/`0` never deletes them. |
| `MAX_SESSIONS` | `20` | Cap on hosted sessions. Each holds a live WhatsApp socket and its own database handles. A new token beyond it gets `503 session_limit`. |
| `DATABASE_URL` | *(unset)* | `postgres://…` moves the session registry, every session's WhatsApp identity and its cache into Postgres, one schema per session. Unset keeps everything in SQLite files under `DATA_DIR`. Media stays under `DATA_DIR` either way. See [Postgres](#postgres). |
| `LOCK_WAIT` | *(unset)* | Go duration (e.g. `2m`). When another process holds the `/data` flock or the Postgres advisory lock, keep retrying for up to this long instead of exiting at once; in HTTP mode the port opens while waiting, `/healthz` answers `200` and every other route `503 instance_lock_wait`. Unset/`0` exits immediately. See [Rolling deploys](#rolling-deploys-cloud-run). |
| `STDIO_SESSION` | `default` | The one session served when `TRANSPORT=stdio`. Created on first start. |
| `ADMIN_TOKEN` | — | **Removed in 0.9.** Setting it is a fatal startup error; `GATEWAY_KEY` now guards every route. See [Upgrading from 0.8](#upgrading-from-08). |
| `AUTH_TOKEN` | *(unset)* | HTTP mode: selects [personal mode](#personal-mode), one session behind this bearer token. Use instead of `GATEWAY_KEY`, never with it. Ignored in stdio mode. |
| `AUTH_TOKEN_FILE` | *(unset)* | Path of a file holding `AUTH_TOKEN`. Setting both is a startup error. |
| `MTLS_CA_FILE` / `MTLS_CERT_FILE` / `MTLS_KEY_FILE` | *(unset)* | **Not implemented.** Setting any of them is a fatal startup error — there is no TLS listener, so they only ever served plaintext. Terminate TLS in a reverse proxy. |
| `WHATSAPP_DEVICE_NAME` | `whatsapp-mcp` | Label shown on the user's phone. |
| `LOG_LEVEL` | `info` | `debug`\|`info`\|`warn`\|`error`. |
| `LOG_FORMAT` | `json` | `json` or `text`. |
| `MEDIA_MAX_BYTES` | `1073741824` (1 GiB) | Cap on `$DATA_DIR/media`. Over the cap, least-recently-requested blobs are evicted. `0` disables the cap. |
| `FFMPEG_PATH` | `/usr/bin/ffmpeg` | Where `send_audio_message` looks for ffmpeg to transcode non-Opus audio. Present in the `-slim` image; absent in the default distroless one, where non-Opus audio is refused instead. |
| `MEDIA_TTL` | *(unset)* | Go duration (e.g. `168h`). Evicts media older than this. Unset/`0` disables age-based eviction. |
| `MEDIA_MAX_UPLOAD_BYTES` | `104857600` (100 MiB) | Largest single `POST /media` body. Over it the request is refused with `413`; unlike `MEDIA_MAX_BYTES` this is a hard limit, not an eviction trigger. |
| `MEDIA_SWEEP_INTERVAL` | `1h` | How often retention runs. A sweep also runs at startup regardless. |

Full env-var contract: [REQUIREMENTS.md](REQUIREMENTS.md#configuration-environment-variables).

In production, deliver the gateway key as a tmpfs-mounted file named by
`GATEWAY_KEY_FILE` (and the operator key by `OPERATOR_KEY_FILE`), not via `-e GATEWAY_KEY` — `-e` exposes the secret to
anyone who can read `/proc/<pid>/environ`.

The server speaks plaintext HTTP and authenticates with the gateway key and
bearer tokens only. Transport encryption and client-certificate auth are
the reverse proxy's job.

## Postgres

By default everything lives in SQLite files on the `/data` volume. Set
`DATABASE_URL` to keep the databases in Postgres instead:

```sh
docker run -d --name whatsapp-mcp \
  -p 127.0.0.1:8081:8081 \
  -v whatsapp-mcp-data:/data \
  -e GATEWAY_KEY="$(cat ~/whatsapp-mcp/.gateway_key)" \
  -e DATABASE_URL='postgres://wamcp:secret@db:5432/wamcp?sslmode=require' \
  angelmanuel/whatsapp-mcp:latest
```

Layout in that database:

| Schema | Holds |
|---|---|
| `whatsapp_mcp` | The session registry (`sessions`: id → token hash, created and last-active times). |
| `wa_<id>` | One per session: whatsmeow's `whatsmeow_*` tables (the linked device's keys) and the cache (`chats`, `messages`, …). Ids too long for a Postgres identifier are shortened and suffixed with a hash. |

- **`/data` is still needed** for media (`/data/sessions/<id>/media`).
- **`DELETE /sessions/{id}`**, `session_close` and the idle sweeper drop the
  session's schema and its media directory.
- **One process per database.** Besides the `/data` flock, the server takes a
  Postgres advisory lock at startup, and another per session, so two containers
  pointed at the same database cannot both drive a session (that would corrupt
  its ratchets). The second one exits with `lock database: another whatsapp-mcp
  process is using this DATABASE_URL` — or, with `LOCK_WAIT`, waits for the
  first to let go (see [Rolling deploys](#rolling-deploys-cloud-run)).
- **Connections:** each open session keeps a pool of up to 5 (one is pinned
  for its lock), plus 3 for the registry and server lock. Budget about
  `5 × MAX_SESSIONS + 3`.
- **pgbouncer** must run in *session* pooling mode: each session's pool sets
  `search_path` as a startup parameter, which transaction pooling does not
  carry.
- **The role needs `CREATE` on the database** to create schemas.
- **Search** uses a generated `tsvector` column (`simple` configuration)
  instead of SQLite's FTS5. A `list_messages` query matches its words as a
  phrase on both backends; tokenisation details differ at the edges.
- There is no SQLite → Postgres copy tool. Switching backends means
  re-pairing; the cache rebuilds itself from WhatsApp's history sync and
  `cache_sync`.

## Rolling deploys (Cloud Run)

Platforms that roll a deploy by starting the new instance *before* stopping
the old one — Cloud Run, a Kubernetes `RollingUpdate` with `maxSurge` — meet
the one-process lock: the new instance finds it held and, by default, exits.
On Cloud Run that is a crash loop, because the old instance is only stopped
once the new one passes its startup probe.

Set `LOCK_WAIT` (e.g. `2m`) to make startup wait instead:

1. The HTTP port opens at once. `/healthz` answers `200`
   `{"status":"ok","state":"waiting_for_lock"}`, so the startup probe passes
   and the platform shifts traffic and sends `SIGTERM` to the old instance.
2. Meanwhile every other route still checks `X-Gateway-Key` (`401
   gateway_key`), then answers `503` with `Retry-After: 5` and
   `{"code":"instance_lock_wait"}`; once the lock is held and sessions are
   opening, `{"code":"starting"}`. Clients see a few seconds of retryable
   errors, not a failed deploy.
3. The old instance, on `SIGTERM`, stops its listener (up to 10s for
   in-flight requests), closes every session and only then releases its
   locks. Even if it is killed first, Postgres drops an advisory lock as soon
   as its connection dies, and the kernel drops a `flock` with the process.
4. The new instance retries every second, takes the lock, opens the sessions
   and serves normally.

If the lock is still held when `LOCK_WAIT` runs out, the process exits
non-zero (`... (still held after LOCK_WAIT=2m)`). Pick a value comfortably
above the platform's shutdown grace period (Cloud Run: 10s by default).
`LOCK_WAIT` never lets two processes hold the lock at once — it only changes
what the second does while waiting.

On Cloud Run, run the service with `--min-instances=1 --max-instances=1`
(sessions are long-lived WhatsApp sockets, and only one instance can hold
the lock), `--no-cpu-throttling`, `DATABASE_URL` for state, and a startup
probe on `/healthz`.

## Media

MCP cannot carry bytes usefully, so attachments never travel through a tool
call in either direction. Bytes move over plain HTTP on the **same port,
with the same gateway key and bearer token** as `/mcp`; tool calls only ever carry the
`/media/<sha256>` pointer to them.

### Downloading

Receiving an attachment is a two-step flow:

1. The agent calls the **`download_media`** tool with `chat_jid` +
   `message_id`. The container fetches the attachment from WhatsApp's CDN,
   stores it content-addressed under `$DATA_DIR/media`, and returns a small
   JSON descriptor — never bytes, never base64:

   ```json
   {
     "media_path": "/media/<sha256>",
     "mime": "video/mp4",
     "size": 4210513,
     "filename": "video_20260804_150405.mp4",
     "sha256": "<sha256>"
   }
   ```

2. Anything that needs the actual file `GET`s `media_path` on the **same
   port, with the same session token**. Media is per session: another
   session's token gets `404` for the same digest.

   ```bash
   curl -H "X-Gateway-Key: $GATEWAY_KEY" \
     -H "Authorization: Bearer $SESSION_TOKEN" \
     http://localhost:8081/media/<sha256> -o video.mp4
   ```

   The route sends `Content-Type`, `Content-Length`, `Content-Disposition`,
   `ETag`, `Last-Modified` and `Cache-Control`, supports `Range` requests
   (`206`), answers `401` without the gateway key or a known bearer (media
   routes never create a session) and `404` for an unknown or
   evicted digest. Repeat `download_media` calls for the same message are
   cache hits and re-download nothing.

Attachments cached before the `media_direct_path` column existed (migration
`004`) only have an expiring CDN URL, which cannot be backfilled. If
`download_media` returns `media_unavailable` for an old message, run
`cache_sync` to re-ingest it and retry.

### Sending

Sending mirrors it, one step earlier:

1. `POST` the bytes to **`/media`**. The container stores them
   content-addressed and answers `201` with the same descriptor shape
   `download_media` returns:

   ```bash
   curl -H "X-Gateway-Key: $GATEWAY_KEY" \
     -H "Authorization: Bearer $SESSION_TOKEN" \
     -H "Content-Type: image/jpeg" \
     --data-binary @holiday.jpg \
     "http://localhost:8081/media?filename=holiday.jpg"
   # {"media_path":"/media/<sha256>","mime":"image/jpeg","size":183422,...}
   ```

   `Content-Type` sets the mimetype (sniffed from the bytes when absent or
   `application/octet-stream`) and `?filename=` names the file, which is
   what a document send shows the recipient. Bodies over 100 MiB are
   refused with `413`; identical bytes uploaded twice are one blob.

2. The agent calls **`send_file`** (or **`send_audio_message`**) with that
   `media_path`:

   ```json
   { "recipient": "34600111222", "media_path": "/media/<sha256>", "caption": "from the trip" }
   ```

   The envelope is chosen from the stored mimetype — `image/*` → image,
   `video/*` → video, `audio/*` → audio, `image/webp` → sticker, anything
   else → document — and `media_type` overrides that when the caller
   disagrees. Forwarding works with no upload at all: pass a `media_path`
   that `download_media` just returned.

   `caption` belongs to `send_file` only, and only on image, video and
   document envelopes: audio and sticker messages cannot carry one, so
   passing it there is rejected rather than silently dropped.
   `send_audio_message` takes `recipient`, `media_path` and `reply_to_id`.

`send_audio_message` sends a **voice note** (PTT), which WhatsApp only plays
as Ogg/Opus. Opus goes out as-is on either image variant; anything else
needs `ffmpeg`. The `-slim` image ships it and transcodes transparently,
while the default distroless image has none — there the call fails with
`invalid_argument` rather than delivering a voice note nobody can play.
Use `send_file` for a plain audio *attachment*, which accepts
mp3/m4a/aac/amr directly.

## Tools

Tools shipping today (35):

- **Cache-backed reads** — `list_chats`, `list_conversations`, `get_chat`,
  `list_messages`, `get_message_context`, `get_last_interaction`,
  `get_contact_chats`, `get_direct_chat_by_contact`, `get_conversation`
- **Contacts** — `search_contacts`, `list_all_contacts`,
  `get_contact_details`, `resolve_jid`
- **Groups** — `get_group_info`
- **Sending** — `send_message` (text), `send_file` (image, video, audio,
  document, sticker), `send_audio_message` (voice note / PTT),
  `send_reaction`
- **Polls** — `send_poll`, `vote_poll`, `get_poll_results`. Results are
  tallied from vote events as they arrive: WhatsApp offers no way to query
  a poll's standings, so votes cast before the device was linked (or while
  the container was down) are not counted.
- **Media** — `download_media` (returns a descriptor; bytes come from
  `GET /media/<sha256>`, and go in via `POST /media`)
- **Account & presence** (all of these are visible to other WhatsApp
  users) — `set_status_message`, `send_presence`, `send_chat_presence`,
  `subscribe_presence`, `set_disappearing_timer`,
  `set_default_disappearing_timer`, `mark_read`
- **Native** — `ping`, `cache_sync`, `cache_sync_status`, `pairing_start`,
  `pairing_complete`
- **Session** — `session_close` (**destructive**: unlinks the device and
  deletes the session's data; the token then creates a fresh session on its
  next use). HTTP mode only.

Every tool that returns messages also reports the emoji reactions on
them (`reactions`, omitted when there are none), populated from reaction
events as they arrive and backfilled from history sync.

Presence a `subscribe_presence` call asks for arrives asynchronously and is
cached against the contact; read it back through `get_contact_details`
(`presence_observed`, `is_online`, `last_seen_ts`).

For the full picture — including the long list of `whatsmeow`
capabilities not yet exposed (edits, group admin, newsletters,
privacy/blocklist, …) — see
[SUPPORTED.md](SUPPORTED.md). Intentional divergences from the prior
Python reference's argument shapes are tracked in
[CHANGES.md](CHANGES.md).

## Pairing reference

Pairing is driven by the **MCP tools** (`pairing_start`,
`pairing_complete`) — the agent calls `pairing_start`, receives the QR
code, renders it, and polls `pairing_complete` until the link succeeds.

Pairing is driven exclusively through MCP. The former admin HTTP surface
(`/admin/pair/start`, `/admin/unpair`, `/admin/events`, `/admin/status`)
was removed; `make pair-qr` drives the MCP tools directly.

`ping`, `pairing_start`, `pairing_complete`, `cache_sync_status` and
`session_close` are exempt from the readiness gate; every other tool returns a structured
error until the client is ready:

| Code | Meaning | What to do |
|---|---|---|
| `not_paired` | No device credentials on disk — never linked, or unlinked from the phone. | Run `pairing_start`. |
| `not_connected` | Linked, but the socket is not currently authenticated. | Nothing; auto-reconnect retries. Just retry the call. |

Cache-backed reads (`list_chats`, `list_messages`, `get_conversation` and
the rest of the read surface) are exempt from `not_connected`: they answer
from the local SQLite cache and need no socket, so they keep working while
the connection is down. They still require a linked device — with nothing
ever paired there is no cache to read. Anything that touches the network
(sending, group metadata, presence, media downloads) fails with
`not_connected` until the socket recovers.

The two are deliberately distinct. Reporting a linked-but-offline client
as `not_paired` would send callers to `pairing_start`, which refuses with
`already_paired` because the device row is still on disk — a closed loop
with no exit. `ping` reports both facts separately as `paired` and
`connected`.

Full pairing contract — events, error codes — is in
[REQUIREMENTS.md §Pairing](REQUIREMENTS.md#pairing).

## Operational notes

- **One process per `/data` volume.** Ratchet state rotates on every
  message; the binary acquires an exclusive `flock` on `/data/.lock` (and
  each session on `/data/sessions/<id>/.lock`) at startup and exits non-zero
  if another process owns it. With `DATABASE_URL` set, Postgres advisory
  locks play the same role per database and per session. `LOCK_WAIT` turns
  the exit into a bounded wait, for rolling deploys.
- **`/data` is the only persistent volume.** `DELETE /sessions/{id}` (or the
  tenant's own `session_close`) resets one session; `docker volume rm whatsapp-mcp-data` resets them all.
  Preserve the volume across container restarts to avoid re-pairing.
- **Every paired session stays connected** so incoming messages keep
  reaching its cache. Size `MAX_SESSIONS` to your memory budget.
- **Read-only root filesystem compatible** — mount `/` as `ro`,
  `/data` and `/tmp` as `rw`.
- **Healthcheck is built-in** — `whatsapp-mcp --healthcheck` probes the
  unauthenticated `http://127.0.0.1:$PORT/healthz` endpoint. No shell or curl
  needed in the distroless image. It reports process liveness — always 200
  while the server is up, because one phone going offline must not mark a
  container hosting many sessions unhealthy — as `{"status":"ok"}`. With
  `Authorization: Bearer <OPERATOR_KEY>` it adds per-status counts, never ids:
  `{"status":"ok","sessions":{"connected":3,"unpaired":1}}`. While
  waiting under `LOCK_WAIT` it reports
  `{"status":"ok","state":"waiting_for_lock"}` (then `"starting"`) instead.
- **Media is a bounded store, per session.** `$DATA_DIR/sessions/<id>/media`
  holds both attachments fetched by `download_media` and bytes staged via
  `POST /media`, capped by `MEDIA_MAX_BYTES` / `MEDIA_TTL` (and per-request
  by `MEDIA_MAX_UPLOAD_BYTES`). The caps apply to **each** session. Evicting a *downloaded* blob costs a round trip
  on the next `download_media` call, not data — but an *uploaded* blob has
  no origin to re-fetch from, so upload shortly before you send, and treat a
  `not_found` from `send_file` as "upload it again".
- **Rootless Podman**: the image runs as UID 1000 (non-root). Named volumes
  are initialised with the correct ownership automatically. If you switch to a
  bind mount instead, add `--userns=keep-id` so the host directory is writable
  by the container user.
- **No telemetry.** The binary does not phone home.

## Upgrading from 0.9

- **`GET /sessions` and `DELETE /sessions/{id}`** are gone unless you set
  `OPERATOR_KEY`. They then take `Authorization: Bearer <OPERATOR_KEY>`
  instead of the gateway key.
- **`/healthz`** shows session counts only to that same bearer.

## Upgrading from 0.8

0.9 makes sessions implicit and puts the whole HTTP surface behind one
gateway key.

- **Set `GATEWAY_KEY`** (≥ 32 characters) and **unset `ADMIN_TOKEN`**: the
  image refuses to start without the former or with the latter.
- **Every client sends `X-Gateway-Key`** alongside its
  `Authorization: Bearer` header, on `/mcp` and `/media`.
- **Existing sessions keep working**, ids and tokens unchanged; their idle
  clock starts at their `created_at`.
- **`POST /sessions` is gone** (`410`). To add a session, mint a token
  (see [Quick start](#2-mint-a-session-token)) and make a `POST /mcp` with it.
- **`GET /sessions`** now also reports `last_active_at`; it and
  `DELETE /sessions/{id}` take [`OPERATOR_KEY`](#operator-api) instead of
  `ADMIN_TOKEN`.
- **Session tokens** must be 32–512 characters of `A-Z a-z 0-9 - . _ ~`
  (0.8's 43-character tokens qualify).
- **`MAX_SESSIONS`** overflow is now `503 session_limit` on `POST /mcp`
  (was `409` on `POST /sessions`).

## Upgrading from 0.7

**One phone, same setup.** Keep `AUTH_TOKEN`, keep the `/data` volume, swap
the image. The server runs in [personal mode](#personal-mode): clients
connect as before, the phone stays linked, and stored messages are carried
over. Back up the volume first: once upgraded, an older image cannot read
its `cache.db`. From 0.2, also drop `ADMIN_PORT` and any `8082` mapping; the
admin port is gone and pairing happens through MCP.

(0.8 and 0.9 refused to start with `AUTH_TOKEN`, and emptied the message
cache of a migrated volume.)

**Hosting that phone next to others.** With `GATEWAY_KEY` each session has
its own directory, whose name derives from its token. Files are not moved
automatically:

```bash
# 1. Mint the token the session will use, and derive its id.
( umask 077 && openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > ~/whatsapp-mcp/.me_token )
ID="t$(printf 'whatsapp-mcp/session-id\0%s' "$(cat ~/whatsapp-mcp/.me_token)" | sha256sum | cut -c1-32)"

# 2. Stop the old container (keep the volume).
docker stop whatsapp-mcp && docker rm whatsapp-mcp

# 3. Move the old files into that session's directory.
docker run --rm -e ID="$ID" -v whatsapp-mcp-data:/data busybox sh -c '
  mkdir -p /data/sessions/$ID &&
  mv /data/session.db* /data/cache.db* /data/media /data/sessions/$ID/ &&
  chown -R 1000:1000 /data/sessions && chmod 700 /data/sessions/$ID'

# 4. Start the new image with GATEWAY_KEY instead of AUTH_TOKEN (see Quick start).
```

The first `POST /mcp` with that token adopts the directory (its
`sessions.create` log line says `adopted=true`), and the [operator
API](#operator-api), if enabled, shows it as `connected`.

## Building locally

```bash
make build         # bin/whatsapp-mcp
make test          # unit tests with -race
make image         # docker.io/angelmanuel/whatsapp-mcp:dev (distroless)
make image-slim    # …:dev-slim  (debian:bookworm-slim + ffmpeg)
make run-local     # build + run with a local ./data volume
make run-master    # pull :master, run detached; gateway key at ./.gateway_key, token at ./.auth_token
make pair-qr       # render QR for the running container in the terminal
```

## Releases

Releases are cut by [release-please][rp]. Commit messages follow
[Conventional Commits][cc] (`feat:`, `fix:`, `docs:`, `feat!:` …); on
every push to `master`, release-please keeps a
`chore(master): release X.Y.Z` pull request up to date with the next
version and the generated `CHANGELOG.md`.

**Merging that PR is the whole release procedure.** release-please then
tags `vX.Y.Z`, opens the GitHub release and starts the separate `release`
workflow, which builds both image variants for `linux/amd64` +
`linux/arm64`, pushes `X.Y.Z`, `X.Y.Z-slim`, `X.Y`, and (for non-prerelease tags)
`latest` / `latest-slim` to Docker Hub, then appends the immutable
digests and SPDX SBOMs (via `syft`) to that release.

Version bumps follow SemVer with `bump-minor-pre-major`: while the
project is pre-1.0, `feat:` and breaking changes bump the minor, `fix:`
bumps the patch. Pushing a `vX.Y.Z` tag by hand still works and runs the
same build — useful for a one-off or a backfill, but it bypasses the
changelog. To rebuild an existing release, run the `release` workflow from
the Actions tab with its tag.

[rp]: https://github.com/googleapis/release-please
[cc]: https://www.conventionalcommits.org/

## See also

- [SUPPORTED.md](SUPPORTED.md) — what the server actually exposes
  today, mapped against the underlying `whatsmeow.Client` capabilities.
- [REQUIREMENTS.md](REQUIREMENTS.md) — full design & env-var contract.
- [CHANGES.md](CHANGES.md) — every divergence from the Python
  reference, with rationale.
- [DOCKERHUB.md](DOCKERHUB.md) — the trimmed-down README synced to the
  Docker Hub repo overview.

## License

See repository.
