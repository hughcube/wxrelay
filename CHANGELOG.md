# Changelog

All notable changes to this project will be documented in this file.

## [0.2.0] - 2026-12-25

### Added
- Dedicated local control command namespace (`/wxr`, `/wxr ping|status|replay|help`, `/wxrelay` alias, `//wxr` escape passthrough, hot-configurable in Admin UI) that answers directly without forwarding to the LLM harness.
- AES-256-GCM encrypted disk-backed pending replay queue (`DATA_DIR/pending.enc`) with per-item ACK durability across container restarts.
- Encrypted key storage for `CHAT_KEY` and `PUSH_KEY` with eye-reveal & copy buttons and mobile-first responsive redesign in the embedded mTLS Admin Console.
- Same-origin `Origin` / `Sec-Fetch-Site` + `Content-Type: application/json` CSRF protection on all mutating admin routes and DOM event delegation eliminating inline `onclick` handlers.
- Concurrency semaphore (max 2) on `/file` multipart uploads to prevent OOM on 256MB containers.

### Fixed
- Eliminated `WaitForChatUpdates` `select` race that could drop inbound messages on superseded/canceled connections, and added 35s TTL pruning on buffered chat batches.
- Treated repeated client-side `getupdates` `DeadlineExceeded` timeouts as stalled connections (resetting idle HTTP connections and triggering degraded alerts) instead of false-healthy heartbeats.
- Preserved `int64` precision (`UseNumber`) and unescaped HTML characters (`SetEscapeHTML(false)`) when patching missing proxy fields or rewriting escaped control commands.
- Fixed local single-host dev mode routing for `/api/*` and automatic `?token=` extraction into `Authorization: Bearer` in `admin_ui.html`.
- Guarded `handleSessionExpired` poller shutdown with monotonic generation IDs, prevented `/ilink/bot/msg/notifystop/` trailing-slash bypass, mapped `PresignUpload` `ret=-2` to `409 CONTEXT_TOKEN_EXPIRED`, and fixed multi-byte UTF-8 control prefixes.
- Stopped sending `/ilink/bot/msg/notifystop` during normal container `Stop()` restarts (reserved exclusively for explicit `Logout()`), aligned `Ret`/`ErrCode` handling, and added `fsync` to atomic state persistence.

## [0.1.1] - 2026-12-24

### Changed
- Simplified Push API path to a built-in collision-free fixed random prefix (`/p_9f3c7a1e8b4d2f60/*`), removing `PUSH_PATH_PREFIX` configuration and rotation complexity.
- `wxpush.mjs` now accepts `base_url` directly and appends the fixed push prefix automatically (backward-compatible with `push_url`).

## [0.1.0] - 2026-12-24

### Added
- Transparent raw-byte iLink Bot proxy (`/ilink/bot/*`) compatible with OpenClaw and standard iLink harnesses.
- High-entropy random Push API (`/<RANDOM_PUSH_PREFIX>/*`) supporting text, server-assisted file upload, and client-direct Tencent CDN upload.
- AES-256-GCM encrypted credential storage and SHA-256 hashed `CHAT_KEY` / `PUSH_KEY` isolation.
- Single-port strict `API_HOST` / `ADMIN_HOST` routing with mTLS header defense-in-depth (`X-SSL-Client-Verify: SUCCESS`).
- Embedded single-page Admin Console with offline QR code rendering, key management, and live test endpoints.
- Epoch-based single-active-poller takeover (`409 Conflict` to superseded pollers) and dual-poller conflict detection.
- Shared prioritized serialized send queue, in-memory `ret=-2` pending replay queue, and optional signed DingTalk alerts.
- Zero-dependency Node.js `wxpush` CLI and AI Agent Skill (`skill/SKILL.md`).
