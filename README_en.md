# WxRelay

[![CI](https://github.com/hughcube/wxrelay/actions/workflows/ci.yml/badge.svg)](https://github.com/hughcube/wxrelay/actions/workflows/ci.yml)
[![Release](https://github.com/hughcube/wxrelay/actions/workflows/release.yml/badge.svg)](https://github.com/hughcube/wxrelay/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](./LICENSE)

English | [简体中文](./README.md)

**WxRelay** is a lightweight, single-binary, zero-loss transparent proxy and multi-agent push gateway for **WeChat ClawBot** (Tencent's official iLink Bot API `ilinkai.weixin.qq.com`).

It solves the exclusive long-polling lock (`getupdates`) of personal WeChat ClawBot accounts: one primary chat harness (e.g., OpenClaw) connects transparently with zero protocol loss, while any number of background AI agents, CLI tools, or scripts can concurrently push clean text messages and files (PDF, DOCX, ZIP, images, etc.) to your personal WeChat.

---

## Key Features

- **100% Lossless Transparent iLink Proxy (`/ilink/bot/*`)**:
  - Forwards raw JSON payloads byte-for-byte without struct round-tripping—never drops new Tencent fields (`file_item.media`, etc.) and survives upstream protocol upgrades.
  - Zero slash-command hijacking, zero forced prefixes on outbound messages (clean messages ready to forward to WeChat contacts).
  - Swallows downstream `notifystop` calls so restarting a chat harness never kills the proxy's upstream liveness.
  - Epoch-based single-active-poller takeover (`409 Conflict` to superseded pollers + anti-ping-pong conflict detection).
- **Collision-Free Fixed Push Endpoints (`/p_9f3c7a1e8b4d2f60/*`)**:
  - Uses a built-in random path prefix (`/p_9f3c7a1e8b4d2f60/*`) to avoid collisions with Tencent `/ilink/*` routes without requiring any extra path configuration.
  - Supports both **server-side multipart upload** (`/file`) and **client-direct Tencent CDN upload** (`/media/presign` + `/media/send`, consuming **zero file bandwidth** on your relay server).
  - Shared serialized outbound queue with priority for chat responses and throttling for concurrent background pushes.
- **Strict Credential Isolation**:
  - Native WeChat `bot_token` is encrypted at rest with **AES-256-GCM** and never leaves the server.
  - Separate `CHAT_KEY` (for `/ilink/bot/*`) and multiple revocable `PUSH_KEY`s (for `/<RANDOM_PUSH_PREFIX>/*`), stored only as **SHA-256 hashes**.
- **Single-Port Host Isolation & mTLS Admin UI**:
  - Single container, single port (`:8080`), strict `API_HOST` vs `ADMIN_HOST` routing with depth-in-defense `X-SSL-Client-Verify == SUCCESS` verification to prevent Host header / Domain Fronting bypass.
  - Embedded single-page Web Console (zero external CDN dependencies) for browser QR login/renewal, key management, and live test messaging.
- **Privacy-First & Ultra-Lightweight**:
  - Zero chat content or file persistence on disk (stores only encrypted credentials and tiny metadata `< 10 KB`).
  - Static Go binary (~7 MB), `FROM scratch` Docker image (< 10 MB), ~20–40 MB RAM, < 1% CPU.
- **Resilient Keepalive, Isolated Local Control Commands & Encrypted Replay**:
  - Implements iLink `v2.1.10` liveness (`notifystart`, 35s `getupdates` liveness heartbeat, per-user isolated `context_token` & `get_updates_buf` persistence; never sends `notifystop` on normal container restarts).
  - Dedicated **local control command namespace** (default `/wxr`, alias `/wxrelay`, hot-configurable in the mTLS Web Console): send `/wxr` (or `/wxr status` / `replay` / `help`) on WeChat to ping WxRelay directly, refresh `context_token`, and trigger queued replay with **zero LLM token usage and zero collision with downstream `/ping` / `/status` commands** (plus `//wxr ...` escape passthrough).
  - Optional **AES-256-GCM encrypted persistent replay queue (`pending.enc`)** on `ret=-2` that survives container restarts and auto-replays on wake-up.
  - Optional DingTalk signed webhook alerts strictly for actionable events (`ret=-14` session expiry, `ret=-2` sleep replay, dual-poller conflict).
- **Zero-Dependency Agent Skill (`wxpush`)**:
  - Ready-to-use Node.js (`>= 18`) CLI & `SKILL.md` in [`./skill`](./skill) reading `~/.config/wxrelay/config.json`, supporting direct AES-128-ECB CDN file uploads with zero `npm install`.

---

## Architecture

```text
                       ┌── Public API vhost (api.wxrelay.example.com)
                       │   · Lock Host header to api.wxrelay.example.com
                       │   · Strip X-SSL-Client-* headers
Reverse Proxy (Nginx) ─┼──────────────────────────────────────────────┐
                       │                                              ▼
                       └── mTLS Admin vhost (gui.wxrelay.example.com) WxRelay (:8080)
                           · Verify client cert (CA + CRL)            ├── API_HOST   -> /ilink/bot/* (CHAT_KEY)
                           · Lock Host header to gui.wxrelay...       │              -> /<PREFIX>/*  (PUSH_KEY)
                           · Inject X-SSL-Client-Verify=SUCCESS       │              -> /devops/healthcheck
                                                                      └── ADMIN_HOST -> Embedded Web UI (mTLS verified)
                                                                              │
                                                                 Unique UpstreamPoller (native bot_token)
                                                                              ▼
                                                                 ilinkai.weixin.qq.com
```

---

## Quick Start

### 1. Docker Compose (Recommended)

See [`examples/docker-compose.yml`](./examples/docker-compose.yml) and [`.env.example`](./.env.example):

```bash
mkdir -p wxrelay/data
cp .env.example wxrelay/.env
# Edit wxrelay/.env (set API_HOST, ADMIN_HOST, MASTER_KEY, etc.)
docker compose -f examples/docker-compose.yml up -d
```

For production Nginx reverse proxy with single-port mTLS anti-bypass configuration, see:
- [`examples/nginx-api.conf`](./examples/nginx-api.conf)
- [`examples/nginx-admin-mtls.conf`](./examples/nginx-admin-mtls.conf)

### 2. Local Development (Without mTLS Reverse Proxy)

```bash
ADMIN_REQUIRE_MTLS=false ADMIN_DEV_TOKEN=dev-secret DATA_DIR=./data go run ./cmd/wxrelay
```

Then open `http://127.0.0.1:8080/admin?token=dev-secret` (or pass `Authorization: Bearer dev-secret`) to scan the WeChat ClawBot QR code and create keys.

### 3. CLI Subcommands

```bash
wxrelay login                 # Terminal QR login
wxrelay key-create <name>     # Create a push key from CLI
wxrelay chat-key-rotate       # Rotate CHAT_KEY from CLI
```

---

## API Reference

### Main Chat Channel (`/ilink/bot/*`)

Authenticate with `Authorization: Bearer <CHAT_KEY>`. Point your OpenClaw `openclaw-weixin` plugin (or compatible iLink harness) directly to your API origin:

```json
{
  "channels": {
    "openclaw-weixin": {
      "baseUrl": "https://api.wxrelay.example.com",
      "botToken": "chat_xxxxxxxxxxxxxxxx"
    }
  }
}
```

### Multi-Agent Push Channel (`/p_9f3c7a1e8b4d2f60/*`)

Authenticate with `Authorization: Bearer <PUSH_KEY>`.

| Method & Path | Description |
| :--- | :--- |
| `GET /p_9f3c7a1e8b4d2f60/status` | Returns login state, `context_token` age, chat harness online state, and pending replay count |
| `POST /p_9f3c7a1e8b4d2f60/text` | Push clean plain text: `{"text": "Hello", "to_user_id": "(optional)"}` |
| `POST /p_9f3c7a1e8b4d2f60/file` | Server-assisted `multipart/form-data` upload (`file`, optional `filename`, `as_type=auto\|image\|file`, `caption`) |
| `POST /p_9f3c7a1e8b4d2f60/media/presign` | Get Tencent CDN presigned upload URL for direct client-side encrypted upload (zero relay bandwidth) |
| `POST /p_9f3c7a1e8b4d2f60/media/send` | Deliver pre-uploaded `CDNMedia` items (`file_item` / `image_item`) with cached `context_token` |

---

## Agent Skill & `wxpush` CLI

Configure `~/.config/wxrelay/config.json`:

```json
{
  "base_url": "https://api.wxrelay.example.com",
  "push_key": "push_your_push_key",
  "direct_cdn": true
}
```

Run directly with Node.js (`>= 18`, zero dependencies):

```bash
node skill/scripts/wxpush.mjs status
node skill/scripts/wxpush.mjs text "Build succeeded and artifacts are ready."
node skill/scripts/wxpush.mjs file ./report.pdf
node skill/scripts/wxpush.mjs file ./diagram.png --as image --caption "Architecture diagram"
```

See [`skill/SKILL.md`](./skill/SKILL.md) to load `wxpush` directly as an AI Agent Skill.

---

## Understanding Expiration (`ret=-2` & `ret=-14`)

WeChat's iLink protocol has two distinct expiration states:

1. **`context_token` sleep / rate-limit (`ret=-2`)**:
   - WxRelay sends `notifystart`, runs 5-minute `getconfig` keepalives, persists `context_token` across restarts, and refreshes it on **any** inbound message type.
   - If WeChat still returns `ret=-2` after prolonged inactivity, WxRelay optionally holds the item in an **in-memory pending replay queue** (never written to disk) and notifies via DingTalk (if enabled). Sending any character (e.g. `1`) to ClawBot on WeChat immediately replays the queued message/file automatically.
2. **Bot login session expired (`ret=-14`)**:
   - Upstream polling pauses safely to avoid wind-control penalties and triggers a deduplicated DingTalk alert (if enabled).
   - Re-scan the QR code in the mTLS Admin Console to hot-reload the upstream session with **zero container restarts and zero key changes**.

---

## Configuration (Environment Variables)

| Variable | Default | Description |
| :--- | :--- | :--- |
| `LISTEN_ADDR` | `:8080` | HTTP listen address |
| `API_HOST` | *(empty)* | Allowed `Host` for `/ilink/bot/*` and `/<PREFIX>/*` |
| `ADMIN_HOST` | *(empty)* | Allowed `Host` for the Admin Console |
| `DATA_DIR` | `./data` | Directory for encrypted `state.json` |
| `MASTER_KEY` | *(auto)* | AES-256-GCM master key for `bot_token` encryption |
| `ADMIN_REQUIRE_MTLS` | `true` | Require `X-SSL-Client-Verify: SUCCESS` on Admin routes |
| `ADMIN_DEV_TOKEN` | *(empty)* | Fallback bearer token when `ADMIN_REQUIRE_MTLS=false` |
| `SEND_MIN_INTERVAL_MS` | `300` | Minimum interval between outbound WeChat sends |
| `MAX_UPLOAD_MB` | `50` | Max file size for server-side `/file` uploads |
| `PENDING_REPLAY_ENABLED` | `true` | Enable in-memory replay queue on `ret=-2` |
| `PENDING_REPLAY_TTL_MINUTES` | `120` | TTL for in-memory queued replay items |
| `PENDING_REPLAY_MAX_ITEMS` | `20` | Max items kept in memory for replay |
| `DING_TALK_ROBOT_ENABLED` | `true` | Enable DingTalk alerts (requires `DING_TALK_ROBOT_URL`) |
| `DING_TALK_ROBOT_URL` | *(empty)* | Full DingTalk robot webhook URL |
| `DING_TALK_ROBOT_SECRET` | *(empty)* | DingTalk robot signing secret (`SEC...`) |

---

## Security & Contributing

- Please review [SECURITY.md](./SECURITY.md) for deployment hardening and vulnerability reporting.
- Contributions are welcome! See [CONTRIBUTING.md](./CONTRIBUTING.md).

## License

[MIT](./LICENSE)
