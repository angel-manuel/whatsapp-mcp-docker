# whatsapp-mcp

Single-container WhatsApp [Model Context Protocol](https://modelcontextprotocol.io)
server for AI agents (Claude Code, Cursor, any MCP HTTP client). Pull the
image, run it, and your agent pairs the phone and controls WhatsApp — all
through MCP.

Built on [`whatsmeow`](https://github.com/tulir/whatsmeow). Ships 35
MCP tools today (cache-backed chat / message reads, contact and group
lookup, `send_message`, `send_file`, `send_audio_message`,
`send_reaction`, polls, `download_media`,
account status / presence / disappearing-timer / read-receipt controls,
`ping`, `cache_sync` / `cache_sync_status`, plus native `pairing_start` /
`pairing_complete`); coverage and gaps are tracked
in [SUPPORTED.md](https://github.com/angel-manuel/whatsapp-mcp-docker/blob/master/SUPPORTED.md).
Source, full docs, and changelog:
**[github.com/angel-manuel/whatsapp-mcp-docker](https://github.com/angel-manuel/whatsapp-mcp-docker)**.

> ⚠️ Unofficial. Uses an unofficial WhatsApp protocol implementation.
> Use at your own risk; WhatsApp may rate-limit or ban accounts that
> misuse automation.

## Tags

| Tag | Base | Use when |
|---|---|---|
| `latest` | distroless/static, non-root, no shell | **Default.** Smallest, hardest to misuse. |
| `latest-slim` | `debian:bookworm-slim` + `ffmpeg` + `tini` | You want a shell for triage, or you want `send_audio_message` to accept audio that is not already Ogg/Opus — `ffmpeg` transcodes it. On the distroless image non-Opus audio is refused rather than sent unplayable. |
| `X.Y.Z`, `X.Y.Z-slim` | (as above) | Immutable per-release pins (no `v` prefix — Docker tag convention). **Pin by digest in production.** |

Both variants are multi-arch: `linux/amd64`, `linux/arm64`.

## Quick start

One container hosts many WhatsApp sessions — one per linked phone, each
with its own bearer token, identity, cache and media. Every request sends
the deployment's `X-Gateway-Key` plus `Authorization: Bearer <session token>`;
the token is chosen by the client, and its first `POST /mcp` creates the
session.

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

- `8081` — MCP HTTP transport, media byte routes, `/healthz` and the optional `/sessions` operator API.
  Without `GATEWAY_KEY` (≥ 32 characters) the server refuses to start.
- `/data` — the only writable volume; holds `sessions.db` and one
  `sessions/<id>/` directory per session. Preserve it across restarts to
  keep paired sessions.

### 2. Mint a session token

```bash
( umask 077 && openssl rand -base64 32 | tr '+/' '-_' | tr -d '=' > ~/whatsapp-mcp/.me_token )
```

Any 32–512 random-looking characters of `A-Z a-z 0-9 - . _ ~` work. The
server stores only its hash. The `session_close` tool unlinks
and wipes a session from inside it. To list and delete sessions from outside,
set `OPERATOR_KEY`: `GET /sessions` and `DELETE /sessions/{id}` then accept
`Authorization: Bearer <OPERATOR_KEY>`. Without it they do not exist.

### 3. Configure the MCP in Claude Code

```bash
claude mcp add --transport http whatsapp http://localhost:8081/mcp \
  --header "X-Gateway-Key: $(cat ~/whatsapp-mcp/.gateway_key)" \
  --header "Authorization: Bearer $(cat ~/whatsapp-mcp/.me_token)" \
  --scope user
```

Restart Claude Code, run `/mcp`, and `whatsapp` should be listed as
`connected`.

Then **ask Claude to pair the device** — it calls `pairing_start`
through MCP, gets back the QR code, and renders it for you. Scan it in
WhatsApp → Linked devices → **Link a device**. Claude polls
`pairing_complete` until success.

For project-scoped wiring (committed alongside a repo), use
`--scope project`; that writes to `./.mcp.json`. Don't commit the
secrets — the `${WHATSAPP_MCP_GATEWAY_KEY}` and
`Bearer ${WHATSAPP_MCP_AUTH_TOKEN}` forms work once you export the
variables in the shell that launches Claude Code.

> **Upgrading from 0.8?** `ADMIN_TOKEN` and `POST /sessions` are gone; set
> `GATEWAY_KEY` and send it as `X-Gateway-Key`. Existing sessions and tokens
> keep working. See "Upgrading from 0.8" in the GitHub README.
>
> **Upgrading from 0.7 or earlier?** Keep `AUTH_TOKEN` and the `/data`
> volume and swap the image. No re-pairing needed. Back up the volume first.

> **Claude Desktop** only speaks **stdio** MCP, not HTTP. Run the
> container with `-e TRANSPORT=stdio` and wrap it with a stdio bridge,
> or use Claude Code (which speaks HTTP natively).

## Configuration

| Var | Default | Notes |
|---|---|---|
| `TRANSPORT` | `http` | `http` (many sessions behind `GATEWAY_KEY`) or `stdio` (one session, `STDIO_SESSION`, no keys). |
| `PORT` | `8081` | Serves `/mcp`, the media byte routes (`POST /media`, `GET /media/<sha256>`), `/sessions` and `/healthz`. |
| `DATA_DIR` | `/data` | Persistent state: `sessions.db` (ids → token hashes) and `sessions/<id>/` (`session.db`, `cache.db`, `media/`). |
| `AUTH_TOKEN` / `AUTH_TOKEN_FILE` | *(unset)* | Personal mode: one phone, with this bearer token as the only credential. Use instead of `GATEWAY_KEY`. |
| `GATEWAY_KEY` | — | **Required in http mode** unless `AUTH_TOKEN` is set, ≥ 32 characters. Every request but `/healthz` and the operator API must send it as `X-Gateway-Key`. |
| `GATEWAY_KEY_FILE` | *(unset)* | File holding the gateway key, instead of `GATEWAY_KEY`. |
| `OPERATOR_KEY` / `OPERATOR_KEY_FILE` | *(unset)* | Optional, ≥ 32 characters, ≠ `GATEWAY_KEY`. Turns on `GET /sessions` and `DELETE /sessions/{id}`, which need only `Authorization: Bearer <OPERATOR_KEY>`, and shows `/healthz` session counts to it. Unset: neither exists. |
| `SESSION_IDLE_TTL` | *(unset)* | Go duration ≥ `1h` (e.g. `720h`): idle sessions are logged out and deleted. Unpaired sessions count as idle from creation. Unset = never. |
| `MAX_SESSIONS` | `20` | Cap on hosted sessions; a new token beyond it gets `503`. |
| `STDIO_SESSION` | `default` | The one session served in stdio mode. |
| `LOCK_WAIT` | *(unset)* | Go duration (e.g. `2m`): wait this long for another process to release the instance lock instead of exiting — for rolling deploys (Cloud Run). The port opens while waiting: `/healthz` → `200`, other routes → `503 instance_lock_wait`. Unset = exit at once. |
| `MTLS_CA_FILE` / `MTLS_CERT_FILE` / `MTLS_KEY_FILE` | *(unset)* | **Not implemented.** Setting any of them is a fatal startup error — there is no TLS listener. Terminate TLS in a reverse proxy. |
| `WHATSAPP_DEVICE_NAME` | `whatsapp-mcp` | Label shown on the user's phone. |
| `LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error`. |
| `LOG_FORMAT` | `json` | `json` or `text`. |
| `MEDIA_MAX_BYTES` | `1073741824` | Cap on each session's `media/`; least-recently-requested evicted first. `0` = unlimited. |
| `MEDIA_TTL` | *(unset)* | Go duration (e.g. `168h`); evicts older media. Unset = disabled. |
| `MEDIA_SWEEP_INTERVAL` | `1h` | Retention sweep period; also runs at startup. |
| `MEDIA_MAX_UPLOAD_BYTES` | `104857600` | Largest single `POST /media` body; over it the request is refused with `413`. |
| `FFMPEG_PATH` | `/usr/bin/ffmpeg` | Where `send_audio_message` looks for ffmpeg to transcode non-Opus audio. Present in `-slim`, absent in the distroless image (where non-Opus audio is refused). |

In production, deliver the gateway key as a tmpfs-mounted file named by
`GATEWAY_KEY_FILE`, not via `-e` — `-e` exposes the secret to anyone who
can read `/proc/<pid>/environ`.

The server speaks plaintext HTTP. Anything needing transport encryption or
client-certificate auth must front it with a reverse proxy.

## Tools

35 MCP tools today: cache-backed chat / message reads
(`list_chats`, `list_conversations`, `get_chat`, `list_messages`,
`get_message_context`, `get_last_interaction`, `get_contact_chats`,
`get_direct_chat_by_contact`, `get_conversation`), contacts (`search_contacts`,
`list_all_contacts`, `get_contact_details`, `resolve_jid`), `get_group_info`,
`send_message` (text), `send_file` (image / video / audio / document /
sticker), `send_audio_message` (voice note), `send_reaction`,
polls (`send_poll`, `vote_poll`, `get_poll_results`),
`download_media`, account and presence controls
(`set_status_message`, `send_presence`, `send_chat_presence`,
`subscribe_presence`, `set_disappearing_timer`,
`set_default_disappearing_timer`, `mark_read`), and the native `ping`,
`cache_sync`, `cache_sync_status`, `pairing_start`, `pairing_complete`,
and the destructive `session_close` (unlink and delete this session).
Every message-returning read tool also reports the emoji reactions on each
message.
Full coverage matrix and
not-yet-supported list:
[SUPPORTED.md](https://github.com/angel-manuel/whatsapp-mcp-docker/blob/master/SUPPORTED.md).

The seven account and presence tools mutate state other WhatsApp users can
see — the profile `About` text, online and per-chat typing presence,
disappearing-message timers and read receipts. Each says so in its tool
description so an agent surfaces it before acting.

Bytes never travel through MCP. `download_media` returns a JSON descriptor;
fetch the file from `GET /media/<sha256>` on the same port with the same
bearer token. Sending is the mirror image: `POST /media` with the file as
the body returns a `media_path`, and `send_file` / `send_audio_message`
take that reference.

## Operational notes

- **Non-root** (UID 1000). No `NET_ADMIN` / `SYS_ADMIN` needed.
- **Read-only root filesystem compatible** — mount `/` as `ro`,
  `/data` (and `/tmp`) as `rw`.
- **Media is a bounded store** — `$DATA_DIR/media` holds attachments fetched
  by `download_media` *and* bytes staged via `POST /media`, capped by
  `MEDIA_MAX_BYTES` / `MEDIA_TTL`. An evicted download is re-fetched on the
  next call; an evicted upload has no origin to re-fetch from, so upload
  shortly before sending.
- **One process per `/data`.** Ratchet state rotates on every message;
  startup acquires an exclusive `flock` on `/data/.lock` and exits
  non-zero if another process owns it.
- **Rootless Podman**: image is non-root (UID 1000). Named volumes are
  chowned automatically; bind mounts require `--userns=keep-id`.
- **No telemetry.** The binary does not phone home.

## Source & support

- **Repository / issues**: [github.com/angel-manuel/whatsapp-mcp-docker](https://github.com/angel-manuel/whatsapp-mcp-docker)
- **Design**: [REQUIREMENTS.md](https://github.com/angel-manuel/whatsapp-mcp-docker/blob/master/REQUIREMENTS.md)
- **Tool divergences**: [CHANGES.md](https://github.com/angel-manuel/whatsapp-mcp-docker/blob/master/CHANGES.md)
