# WhatsApp MCP (Docker) — Requirements

A single-container, Go-native [Model Context Protocol](https://modelcontextprotocol.io) server for WhatsApp, built on [`whatsmeow`](https://github.com/tulir/whatsmeow).

## Goals

1. **One Docker image.** Everything the server needs runs in a single container — no sidecars, no `docker-compose` bundle. Pair-brokerage, MCP transport, and session persistence are all in-process.
2. **One Go binary.** The library layer (`whatsmeow`) and the MCP layer (`mark3labs/mcp-go` or the official Go SDK) are linked into a single static-ish executable. No inter-process HTTP hop, no shared-secret between processes, no second language runtime.
3. **Full tool parity with `FelixIsaac/whatsapp-mcp-extended`.** All 41 tools that project exposes are available, with equivalent names and argument shapes to minimise migration friction.

Design-wise the container is also intended to be safely embeddable behind an external approval/permission/auth layer that proxies MCP tool calls — it should not assume it is the security boundary.

## Multi-session

One process hosts up to `MAX_SESSIONS` WhatsApp sessions. A session is one linked phone with its own bearer token and its own directory, `$DATA_DIR/sessions/<id>/`, holding `session.db`, `cache.db` and `media/`. Nothing a session stores is reachable through another session's token.

- **Gateway key.** In HTTP mode `GATEWAY_KEY` is mandatory (the server refuses to start without it) unless `AUTH_TOKEN` selects personal mode. Every route except `/healthz` and the operator routes requires `X-Gateway-Key` to match (constant-time) before anything else is looked at; otherwise `401 {"code":"gateway_key"}`. There is no anonymous HTTP mode.
- **Personal mode.** `AUTH_TOKEN` (HTTP mode) instead of `GATEWAY_KEY` serves exactly one session, rooted at `$DATA_DIR` itself (the pre-0.8 layout), to requests bearing that token (any length, constant-time compare; short ones log a warning); anything else but `/healthz` is `401`. No implicit sessions, operator routes, `session_close` or idle sweep. Combining it with `GATEWAY_KEY` or `OPERATOR_KEY` is a fatal startup error.
- **Implicit sessions.** Session tokens are minted by the client (the gateway in front), never by this server. The first `POST /mcp` with a well-formed but unknown token creates an empty, `unpaired` session and serves the request. Well-formed = 32–512 characters of `A-Z a-z 0-9 - . _ ~` with at least 8 distinct characters; anything else is `401 invalid_token`. Only the token's SHA-256 is persisted (in `$DATA_DIR/sessions.db`). The session id is `t` + 32 hex characters of `sha256("whatsapp-mcp/session-id\0" + token)`. Concurrent first requests with one token create one session. Over `MAX_SESSIONS` → `503 session_limit`.
- `/media`, `/media/{sha256}` and non-POST `/mcp` never create sessions: unknown token → `401`.
- `DELETE /sessions/{id}` → best-effort unlink from the phone, then wipe the session's storage. The token stops resolving before teardown starts; reusing it afterwards waits for the wipe, then creates a fresh session.
- **Operator key.** Optional `OPERATOR_KEY` (HTTP mode, ≥ 32 characters, ≠ `GATEWAY_KEY`). `GET /sessions` and `DELETE /sessions/{id}` exist only when it is set (`404` otherwise) and require only `Authorization: Bearer <OPERATOR_KEY>` (constant-time over SHA-256 digests), else `401 {"code":"operator_key"}`. That bearer is never resolved as a session token, and the operator key presented on `/mcp` or `/media` is `401 invalid_token`.
- `GET /sessions` → each session's id, `created_at`, `last_active_at` and status: `unpaired`, `connected`, `disconnected`, `logged_out`, or `error` (failed to open at startup). `POST /sessions` → `410`.
- `session_close` (MCP tool, HTTP mode only) → the calling session's own `DELETE`, guarded by `confirm:true`.
- `SESSION_IDLE_TTL` → a sweeper deletes sessions idle that long: since their last request when a device is linked, since creation when unpaired (unless used in the last 10 minutes); `error` sessions are never swept. Activity is persisted at most once a minute per session.
- Every paired session stays connected so its cache keeps receiving messages.
- Stdio mode serves exactly one session, `STDIO_SESSION`, without a gateway key, token or `session_close`.

Out of scope for now: encrypting each session's whatsmeow rows with a key derived from its token. That would protect sessions that are not connected when a disk is stolen, but not live ones, which need the key in memory to receive messages.

## Non-goals

- Web dashboard bundled inside the container (pair flow is programmatic; any UI lives upstream).
- Full historical message export (bounded by what WhatsApp's multidevice sync delivers).
- Broadcast lists, voice/video calls.
- Coupling to any specific deployment target (compose, Kubernetes, systemd, local dev all must work).

## Tool surface

41 tools, same names as the upstream reference, grouped for readability.

> **This section is the target surface, not the shipped one.** Names below
> without a ✅ are requirements still to be built. For what the binary
> actually registers today, see [SUPPORTED.md](SUPPORTED.md) — the
> authoritative source is `internal/tools/register.go`, `internal/mcptools/`,
> and `internal/mcp/ping.go`.

**Messages / chats (8)**
`list_messages`, `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction`, `get_message_context`, `request_history`

**Sending (4)**
✅ `send_message` (text), ✅ `send_file` (image / video / audio / document /
sticker envelopes), ✅ `send_audio_message` (voice note / PTT). Planned, not
yet implemented: `send_reaction`.

Both media tools take a `media_path` reference rather than bytes or a local
filesystem path — see "Media byte routes" below.

**Message editing / state (3)**
`edit_message`, `delete_message`, `mark_read`

**Media (1)**
`download_media`

**Contacts (6)**
`search_contacts`, `get_contact_details`, `list_all_contacts`, `set_nickname`, `get_nickname`, `remove_nickname`, `list_nicknames` (local-only alias/notes store)

**Groups (8)**
`get_group_info`, `create_group`, `add_group_members`, `remove_group_members`, `promote_to_admin`, `demote_admin`, `leave_group`, `update_group`

**Polls (1)**
✅ `send_poll` — named `send_poll`, not `create_poll`, to match the
`send_message` convention every other outbound tool follows. Noted in
[CHANGES.md](CHANGES.md).

**Presence (2)**
`set_presence`, `subscribe_presence`

**Profile / privacy (4)**
`get_profile_picture`, `get_blocklist`, `block_user`, `unblock_user`

**Newsletters / channels (3)**
`follow_newsletter`, `unfollow_newsletter`, `create_newsletter`

Each tool's input schema, output shape, and error semantics MUST match the upstream Python reference unless the Go binding surfaces a strictly better type (e.g. typed JID instead of loose strings). Breaking divergences require a note in `CHANGES.md`.

Beyond the parity surface, the Go build also exposes `get_conversation` — a native, additive read tool with no upstream equivalent. It is the canonical "what's the latest with this person?" front door: it merges every chat for a contact across their phone JID (…@s.whatsapp.net) and privacy LID (…@lid) into one newest-first, de-duplicated timeline of enriched messages. The lower-level per-JID read tools (e.g. `get_direct_chat_by_contact`, `get_contact_chats`) are unchanged and remain available for power use. Like the other cache reads, it is subject to the `not_paired` gate.

Polls also gain two native read/write tools with no upstream equivalent — `vote_poll` and `get_poll_results` — because a poll nobody can answer or count is not a feature. Both are documented in `CHANGES.md`; `get_poll_results` reads a tally the ingestor accumulates locally, since neither whatsmeow nor the WhatsApp protocol can be asked for a poll's standings.

In addition to the parity surface, the Go build exposes 2 native pairing tools — `pairing_start`, `pairing_complete` — for agents that drive pairing through the MCP transport. They are the only pairing path (the admin HTTP SSE endpoints were removed in `99b0ce7`); concurrent flows are serialised at the wa layer (`adminMu` + `ErrPairInProgress`). These tools, plus `ping`, are exempt from the `not_paired` gate so that a pre-pair agent can bootstrap itself. In HTTP mode it also exposes `session_close`, which logs the calling session out and deletes it (same gate exemption: an abandoned unpaired session must be closable).

`download_media`, `send_file` and `send_audio_message` diverge from the upstream reference in one deliberate way: bytes never pass through the tool call, in either direction. `download_media` returns a *descriptor*; the send tools take one. See §Media transfer.

## Architecture

```
+--------------------------- container ---------------------------+
|                                                                  |
|  Go binary (static-ish, distroless / debian-slim runtime)       |
|                                                                  |
|   whatsmeow client <---- WS (TLS) ----> web.whatsapp.com         |
|       |                                                          |
|       | in-process calls                                         |
|       v                                                          |
|   MCP server (stdio or HTTP/SSE on :PORT)                       |
|       |                                                          |
|       +---- POST /media  +  GET /media/{sha256}                  |
|             on the SAME :PORT, same bearer                       |
|             (bytes only; MCP cannot carry them)                  |
|                                                                  |
|   SQLite + blobs:                                                |
|     /data/session.db  (whatsmeow sqlstore: device, ratchet, ...) |
|     /data/cache.db  (chats, messages, contacts, nicknames, polls)|
|     /data/media/    (attachment blobs in + out, content-addressed)|
|                                                                  |
|   ffmpeg  (shelled out, optional, for audio transcode to Opus)  |
|            used by send_audio_message; -slim image only          |
|                                                                  |
+------------------------------------------------------------------+
```

- The MCP tool layer calls `whatsmeow` functions directly — no internal RPC.
- Two SQLite files in a single `/data` volume: one owned by `whatsmeow` (crypto + protocol state), one owned by this project (mirror of chats / messages / contacts + local metadata like nicknames).
- Only `/data` is persistent. The rest of the filesystem MAY be mounted read-only by the operator.

## Transports

1. **HTTP/SSE MCP** on `BIND_ADDR:PORT` (primary). Suitable for out-of-container MCP clients and for proxying behind another service. Authentication is mandatory when HTTP is enabled (see Security).
2. **stdio MCP** (local-dev mode). When `TRANSPORT=stdio`, the binary speaks MCP on stdin/stdout. Intended for Claude Desktop / `mcp` CLI / test harnesses. The media byte routes are HTTP-only and therefore unavailable in stdio mode: `download_media` still stores the file under `$DATA_DIR/media`, but with no way to POST bytes in, the media send tools can only forward media the container already holds.

## Media transfer

MCP has no useful way to carry binary payloads, and putting attachment bytes into an agent's context is wasteful even when it is possible. Media is therefore split in two:

- **`download_media`** (MCP tool) — input `{ chat_jid, message_id }`. Fetches the attachment from WhatsApp's CDN, stores it content-addressed at `$DATA_DIR/media/<sha256>.<ext>`, and returns `{ media_path, mime, size, filename, sha256 }`. The call is idempotent: a digest already stored is a cache hit with no network I/O. Errors: `not_found` (message not cached), `no_media` (message carries no attachment), `media_unavailable` (locator expired or CDN failure), `internal`.
- **`GET /media/{sha256}`** (HTTP) — mounted on the same listener as `/mcp`, behind the same bearer auth. Sends `Content-Type`, `Content-Length`, `Content-Disposition`, `ETag`, `Last-Modified` and `Cache-Control`; supports `Range` (`206`). `401` without a valid bearer, `404` for an unknown or evicted digest. The path segment MUST be validated as a 64-character hex digest before any filesystem access.
- **`POST /media`** (HTTP) — the inbound mirror, same listener, same bearer auth. The request body is the raw file; `Content-Type` names the mimetype (sniffed from the leading bytes when absent or `application/octet-stream`) and `?filename=` names the file. Answers `201` with the same `{ media_path, mime, size, filename, sha256 }` descriptor, `400` for an empty body, `413` above `MEDIA_MAX_UPLOAD_BYTES` (default 100 MiB), `405` for a non-POST/PUT method. A caller's mistake MUST NOT be reported as `500`. Storage is content-addressed and idempotent, so re-uploading identical bytes is a cache hit. The payload MUST be spooled to disk rather than buffered whole in memory.
- **`send_file` / `send_audio_message`** (MCP tools) — take `media_path` (a `/media/<sha256>` reference, a bare digest, or a gateway URL ending in one), never bytes, never base64, and never a local filesystem path. A message this server sends is mirrored into the cache with the plaintext digest of what went on the wire, so `download_media` resolves our own sends out of the store.

These are the only non-MCP routes the container serves, and they exist solely because MCP structurally cannot transfer bytes. They do not reopen the `:8082` admin API removed in `99b0ce7`.

### Outbound audio

Voice notes (`send_audio_message`, PTT) are Ogg/Opus or they are nothing: WhatsApp will accept another codec on the wire and then fail to play it, which is indistinguishable from a silent send failure. The contract is therefore two-sided and MUST fail closed:

- Input already Ogg/Opus (decided by the magic number, not the declared mimetype) → uploaded as-is.
- Otherwise, `FFMPEG_PATH` resolves to an executable → transcoded to mono 48 kHz Opus, and the converted blob is stored so the cached row and `download_media` agree with what the recipient received.
- Otherwise → `invalid_argument` naming the probed path and the `-slim` image, rather than an unplayable send.

`send_file` applies the same rule with a wider allow-list (`audio/ogg`, `audio/opus`, `audio/mpeg`, `audio/mp4`, `audio/aac`, `audio/amr` play as attachments), and sends without `PTT`.

`media_direct_path` (migration `004`) is what makes downloads durable: the pre-signed `media_url` expires, the direct path does not. It is only present on the live protobuf at ingest time and CANNOT be backfilled, so messages ingested before that migration may only be downloadable until their URL expires. `download_media` MUST say so explicitly and point at `cache_sync` rather than returning an opaque failure.

Retention: `$DATA_DIR/media` is a cache, not a system of record. It is bounded by `MEDIA_MAX_BYTES` (least-recently-requested evicted first) and optionally `MEDIA_TTL`, swept at startup and every `MEDIA_SWEEP_INTERVAL`. An evicted *download* costs a re-download, not data. An evicted *upload* has no origin to re-fetch from, so the send tools MUST report a missing digest as `not_found` with instructions to upload again, and callers should upload shortly before sending rather than staging bytes for long periods.

## Pairing

The container MUST expose pairing programmatically so that an external UI (or an MCP-driven agent) can broker it without shipping its own whatsmeow client. Pairing is driven entirely through the MCP tools below, on top of `wa.Client.StartPairing`. Only one flow may be open at a time; a second caller receives `pair_in_progress` until the first flow ends.

> The admin HTTP surface that previously fronted pairing (`POST /admin/pair/start`, `POST /admin/pair/phone`, `POST /admin/unpair`, on `:ADMIN_PORT`) was removed in `99b0ce7`. Everything that can be a tool is a tool.

### Pairing — MCP tools

These two tools target agents that authenticate through the same bearer-token MCP transport (and any auth gateway proxying it). They are exempt from the `not_paired` gate.

- `pairing_start` — input `{ "phone"?: string }`. Without `phone`, opens a QR flow and returns `{ "status": "awaiting_scan", "code": "<raw QR>", "timeout_ms": <int> }`. With `phone`, also requests a phone linking code and returns `{ "status": "awaiting_phone_link", "linking_code": "ABCD-EFGH", "code": "<latest QR>", "timeout_ms": <int> }`. If the first QR has not been emitted within an internal timeout (rare; whatsmeow normally emits within ~1s), the QR-mode response degrades to `{ "status": "pending" }` and the caller should poll `pairing_complete` for the code. Errors: `already_paired`, `pair_in_progress`, `not_pairing` (only when `phone` is supplied — indicates the freshly-opened flow was already torn down by a concurrent unpair), `internal`.
- `pairing_complete` — input `{ "wait_seconds"?: integer (0..120, default 60) }`. Polls the in-progress flow. `wait_seconds=0` returns the latest cached event without blocking (status snapshot). Otherwise blocks up to `wait_seconds`, coalescing rotation events and returning either a terminal status (`success`, `timeout`, `error`, `client_outdated`, `scanned_without_multidevice`) or `pending` carrying the newest rotation code. `not_pairing` indicates no flow is active. On `success`, the response also carries `jid` and `pushname` from `wa.Status()`.

Until the client is ready, every MCP tool call MUST return a structured error with a stable code, except for `ping`, `pairing_start`, `pairing_complete` and `cache_sync_status`, which remain callable so agents can detect state and drive the link flow over MCP. Two distinct codes are required:

- `not_paired` — no device credentials on disk. The gate MUST derive this from the on-disk device store, the same predicate `pairing_start` uses to reject with `already_paired`. `pairing_start` is the remedy.
- `not_connected` — the device is linked but the socket is not authenticated. Transient; auto-reconnect retries and the caller need only retry.

Collapsing the two (gating on "logged in" alone) MUST NOT happen: it reports a linked-but-offline client as `not_paired`, which directs the caller to `pairing_start`, which then refuses with `already_paired` because the device row is still present — a closed loop with no exit.

Tools that answer purely from the local cache MUST be exempt from `not_connected` (but NOT from `not_paired`). A dead socket has no bearing on whether the cache can be read, and refusing those calls withholds data already on disk: during the 2026-08-24 outage the cache held 543 chats and 17k messages that no tool would return. The exempt set MUST be derived from the registration boundary — the tools registered by `internal/mcptools`, whose `Register` accepts a `*cache.Store` and nothing else — rather than restated as a literal list that can drift from it.

## Session persistence

- `/data` is the only persistent volume; nuke it to fully reset the device identity.
- Each session's `whatsmeow` `sqlstore` lives in `/data/sessions/<id>/session.db`, or in Postgres schema `wa_<id>` when `DATABASE_URL` is set. Ratchet state rotates on every message, so only one process may drive a session at a time: the binary acquires an exclusive `flock` on `/data/.lock` (and per session on `/data/sessions/<id>/.lock`) at startup and exits non-zero if it is already held. On Postgres it additionally takes a database-wide advisory lock at startup and a per-session advisory lock while each session is open.
- The cache DB at `/data/cache.db` stores the same entities Felix's reference ships: chats, messages, contacts, nicknames, FTS index over message text. It additionally stores poll ballots and votes (`polls`, `poll_options`, `poll_votes`, migration `006`), which have no reference equivalent because poll tallies exist nowhere else — see `get_poll_results` in CHANGES.md. Schema documented in `docs/schema.md`.

## Session lifecycle events

The container MUST surface these events to the outside world (for external orchestrators that drive reconnect UI):

- `logged_out` — WhatsApp unpaired the device (remote). Follow-on tool calls return `not_paired` once the device credentials are gone.
- `stream_replaced` — another process connected with the same keys; this instance is toast.
- `temporary_ban` — includes expire duration.
- `connection_failure` — includes the whatsmeow reason code.
- `connected`, `disconnected` — transport-level state.

Event delivery:
- Mirrored as MCP notifications (`notifications/session`) when the MCP transport supports them.
- Summarised by the `ping` and `cache_sync_status` tools.

When `logged_out` or `stream_replaced` fires, the process MUST NOT silently try to recover with stale credentials. It stays in `not_paired` state and waits for explicit re-pair.

## Configuration (environment variables)

| Var | Default | Purpose |
|---|---|---|
| `TRANSPORT` | `http` | `http` or `stdio` |
| `BIND_ADDR` | `0.0.0.0` | HTTP bind address |
| `PORT` | `8081` | Serves `/mcp`, `POST /media`, `GET /media/{sha256}`, `/sessions` and `/healthz` |
| `DATA_DIR` | `/data` | Persistent state dir: `sessions.db` (id → token hash) and `sessions/<id>/` (`session.db`, `cache.db`, `media/`) per session |
| `LOG_LEVEL` | `info` | `debug`\|`info`\|`warn`\|`error` |
| `LOG_FORMAT` | `json` | `json` or `text` |
| `GATEWAY_KEY` | — | Required in `http` mode unless `AUTH_TOKEN` is set, ≥ 32 characters. Sent by clients as `X-Gateway-Key` on every route but `/healthz` and the operator routes. Never echoed in errors. |
| `GATEWAY_KEY_FILE` | *(unset)* | File holding the gateway key (one trailing newline stripped). Mutually exclusive with `GATEWAY_KEY`. |
| `OPERATOR_KEY` | *(unset)* | Optional, `http` mode: ≥ 32 characters, must differ from `GATEWAY_KEY`. Enables `GET /sessions` and `DELETE /sessions/{id}`, guarded by it alone as `Authorization: Bearer`, and shows `/healthz` counts to that bearer. Never echoed in errors. |
| `OPERATOR_KEY_FILE` | *(unset)* | File holding the operator key. Mutually exclusive with `OPERATOR_KEY`. |
| `SESSION_IDLE_TTL` | *(unset)* | Go duration ≥ `1h`; sessions idle this long are logged out and deleted. Unset/`0` = never. |
| `ADMIN_TOKEN` | — | Removed in 0.9. Setting it is a fatal startup error. |
| `MAX_SESSIONS` | `20` | Cap on hosted sessions. A new token beyond it → `503 session_limit`. |
| `STDIO_SESSION` | `default` | The single session served in `stdio` mode. |
| `LOCK_WAIT` | *(unset)* | Go duration ≥ 0. When the data-dir flock or the Postgres advisory lock is held by another process, retry every second for up to this long instead of exiting. In `http` mode the listener opens first: `/healthz` → `200` with `"state":"waiting_for_lock"` (then `"starting"`), every other route → gateway-key check, then `503` `instance_lock_wait` (then `starting`) with `Retry-After`. Still held at the deadline → non-zero exit. Unset/`0` = exit at once. |
| `DATABASE_URL` | *(unset)* | `postgres://` or `postgresql://` URL. When set, the registry lives in schema `whatsapp_mcp` and each session's whatsmeow store and cache in schema `wa_<id>`; media stays under `DATA_DIR`. Any other scheme is a fatal startup error, which never echoes the value. Unset → SQLite files under `DATA_DIR`. |
| `AUTH_TOKEN` | *(unset)* | `http` mode: selects personal mode. Excludes `GATEWAY_KEY` and `OPERATOR_KEY`. Never echoed in errors. |
| `AUTH_TOKEN_FILE` | *(unset)* | File holding `AUTH_TOKEN`. Mutually exclusive with it. |
| `MTLS_CA_FILE`, `MTLS_CERT_FILE`, `MTLS_KEY_FILE` | *(unset)* | **Not implemented.** Setting any of them in `http` mode is a fatal startup error. No TLS listener exists, so they never encrypted anything or verified a client certificate. If mTLS is ever built, it will be additive to bearer tokens, never a replacement. |
| `WHATSAPP_DEVICE_NAME` | `whatsapp-mcp` | Shown on the user's phone after pairing. |
| `FFMPEG_PATH` | `/usr/bin/ffmpeg` | ffmpeg binary used to transcode audio to Opus for `send_audio_message` (and for `send_file` audio WhatsApp cannot play). Probed per call, not at startup, so an ffmpeg bind-mounted into a running container is picked up without a restart. Present → arbitrary input is transcoded; absent → Opus input is required and anything else is refused with `invalid_argument`, never sent unplayable. |
| `ENABLE_PPROF` | `false` | Exposes `/debug/pprof` when true. |
| `MEDIA_MAX_BYTES` | `1073741824` | Cap on each session's `media/` directory. Over the cap, least-recently-requested blobs are evicted. `0` = unlimited. |
| `MEDIA_TTL` | *(unset)* | Go duration; evicts media older than this. Unset/`0` disables age-based eviction. |
| `MEDIA_SWEEP_INTERVAL` | `1h` | Retention sweep period. A sweep also runs at startup. |
| `MEDIA_MAX_UPLOAD_BYTES` | `104857600` (100 MiB) | Largest single `POST /media` body. A hard refusal (`413`), not an eviction trigger: it bounds what one request can push onto the volume between sweeps. |

No long-lived secrets in env vars in production: operators should deliver the gateway key via a secret store mount (tmpfs file named by `GATEWAY_KEY_FILE`) rather than `-e GATEWAY_KEY`.

## Security posture

- **Non-root.** Runs as UID 1000 (`appuser`). Dockerfile builds this in; no `USER root` in the runtime stage.
- **Capabilities dropped.** No NET_ADMIN, no SYS_ADMIN.
- **Read-only root filesystem compatible.** `/data` and `/tmp` are the only writable paths; the binary must not write anywhere else.
- **Minimal base image.** Distroless static or `debian:bookworm-slim` — decision documented in `docs/image.md`. No shell in the distroless variant.
- **Signed images.** Releases pushed to `ghcr.io/angel-manuel/whatsapp-mcp-docker` and signed with [`cosign`](https://github.com/sigstore/cosign). Consumers pin by digest.
- **Reproducible-ish builds.** `go build -trimpath -buildvcs=false` + pinned base image digests; goal is byte-identical rebuilds from the same commit.
- **Gateway key and session tokens on HTTP.** Every route but `/healthz` and the operator routes requires the gateway key (compared in constant time, over SHA-256 digests so its length does not leak). `/mcp` and `/media` additionally require a session token chosen by the client: ≥ 32 URL-safe characters. Only its SHA-256 is stored, so a copy of the volume does not yield usable tokens. A malformed token is `401`; an unknown one creates a session on `POST /mcp` and is `401` elsewhere.
- **TLS terminates upstream.** The listener is plaintext HTTP; the gateway key and bearer tokens are the only auth this process enforces. Operators needing transport encryption or client-certificate auth must front it with a reverse proxy. Config that claims otherwise fails closed at startup rather than serving plaintext under an mTLS-shaped name.
- **Outbound egress.** The process only needs to reach WhatsApp endpoints; operators running under a strict egress policy should allow at minimum:
  - `*.whatsapp.net`
  - `web.whatsapp.com`
  - `mmg.whatsapp.net`, `media-*.whatsapp.net` (media CDN)
  Exact hostname list published in `docs/egress.md` and kept in sync with whatsmeow's client payload.
- **No telemetry.** The binary does not phone home.

## Observability

- Structured JSON logs to stdout; one event per line; includes `connection_id` (if passed via env) and a stable `event_type`.
- `GET /healthz` — unauthenticated probe; drives the container HEALTHCHECK via `whatsapp-mcp --healthcheck`. Always `200` while the server is up — with many sessions, one phone going offline must not fail the whole container — with `{"status":"ok"}`. A request bearing `OPERATOR_KEY` also gets per-status session counts, `{"status":"ok","sessions":{"connected":2,"unpaired":1}}`: they reveal how many tenants the gateway hosts. Never an id, JID, phone number or push name. Per-session state is `GET /sessions`. While waiting for the instance lock under `LOCK_WAIT`: `{"status":"ok","state":"waiting_for_lock"}`, then `"starting"` while sessions open.
- `ping` (MCP tool) — readiness: liveness + `paired` and `connected` reported separately. Exempt from the readiness gate, so it answers before the device is linked and while it is offline.
- whatsmeow's own logs MUST be routed into the application logger. Leaving them at `waLog.Noop` discards the entire connection lifecycle — reconnect attempts, connect failures, stream errors — which makes a socket that dies and never recovers impossible to diagnose after the fact.
- `cache_sync_status` (MCP tool) — cache counts, last ingested event, current/most-recent sync run.
- Prometheus exposition is not implemented yet.

## Build & release

- `Dockerfile` — multi-stage: Go builder → distroless-static (preferred) runtime. Optional `Dockerfile.slim` variant with shell + ffmpeg for audio transcoding use cases (`send_audio_message` with non-Opus input).
- `Makefile` or `justfile` targets: `build`, `test`, `lint`, `image`, `run-local`.
- CI (GitHub Actions): unit tests, `go vet`, `staticcheck`, image build + push on tag, cosign sign.
- Versioning: SemVer; `v0.x` until tool surface is stable. Each release publishes both a `:vX.Y.Z` tag and an immutable digest.
- SBOM published alongside each image (`syft` → SPDX).

## Compatibility commitments

- **MCP protocol**: track the current MCP spec; bump major on breaking protocol changes.
- **whatsmeow**: pinned to a known-good commit in `go.mod`; upgrade cadence ~monthly or when WhatsApp forces it. Each whatsmeow bump gets a release note describing observed behavioural changes.
- **Tool surface**: argument/output shape stable within a minor version; additions allowed in minor, breaks require a major.

## Testing

- Unit tests for all pure helpers (JID parsing, pagination, schema migrations).
- Integration tests against whatsmeow's in-memory store for non-networked paths.
- A manual end-to-end harness (`tests/e2e/`) that runs against a real WhatsApp account via a dev phone; not part of CI, documented in `docs/e2e.md`.

## Open questions (tracked in issues, not blocking v1)

- Primary MCP transport default: `http` vs `stdio`. Current lean: `http` for hosted, `stdio` for local dev (`TRANSPORT=` env switches).
- Incoming-message delivery: polling via `list_messages(since=...)` is guaranteed; MCP notifications for new messages are desirable but some clients do not subscribe.
- Auto-ffmpeg vs BYO-Opus: ship both image variants and let operators pick.
- Keeping the cache DB small: eviction policy for old media metadata / messages older than N days.

## References

- `whatsmeow`: https://github.com/tulir/whatsmeow
- Reference Python MCP: https://github.com/lharries/whatsapp-mcp
- Extended reference (tool parity target): https://github.com/FelixIsaac/whatsapp-mcp-extended
- `mcp-go`: https://github.com/mark3labs/mcp-go
- MCP spec: https://modelcontextprotocol.io
