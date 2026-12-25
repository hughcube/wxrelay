# Security Policy

## Security Architecture

WxRelay is designed around defense-in-depth:
- Native WeChat `bot_token` is encrypted at rest using **AES-256-GCM** and never returned by any API endpoint.
- Downstream `CHAT_KEY` and `PUSH_KEY` values are verified using constant-time **SHA-256** hash comparison and encrypted at rest using **AES-256-GCM** (so authenticated operators inside the mTLS Admin Console can reveal or copy keys on demand).
- Optional `ret=-2` pending replay items are encrypted at rest with **AES-256-GCM** in `DATA_DIR/pending.enc` and purged immediately after confirmed delivery.
- Admin routes are strictly isolated by `ADMIN_HOST`, enforce `X-SSL-Client-Verify: SUCCESS` by default (`ADMIN_REQUIRE_MTLS=true`), and protect mutating endpoints (`POST`/`PATCH`/`DELETE`) against cross-site CSRF via same-origin `Sec-Fetch-Site` / `Origin` and `Content-Type: application/json` validation.
- Always lock the upstream `Host` header in your reverse proxy and strip `X-SSL-Client-*` headers on public vhosts to prevent Domain Fronting / Host header bypass.

## Reporting a Vulnerability

If you discover a security vulnerability, please **do not** open a public GitHub issue.
Instead, report it privately via GitHub Security Advisories on this repository so we can coordinate a fix before disclosure.
