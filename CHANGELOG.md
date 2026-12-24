# Changelog

All notable changes to this project will be documented in this file.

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
