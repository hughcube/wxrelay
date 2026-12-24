# Security Policy

## Security Architecture

WxRelay is designed around defense-in-depth:
- Native WeChat `bot_token` is encrypted at rest using **AES-256-GCM** and never returned by any API endpoint.
- Downstream `CHAT_KEY` and `PUSH_KEY` values are stored exclusively as **SHA-256 hashes** and verified with constant-time comparison.
- Admin routes are strictly isolated by `ADMIN_HOST` and enforce `X-SSL-Client-Verify: SUCCESS` by default (`ADMIN_REQUIRE_MTLS=true`).
- Always lock the upstream `Host` header in your reverse proxy and strip `X-SSL-Client-*` headers on public vhosts to prevent Domain Fronting / Host header bypass.

## Reporting a Vulnerability

If you discover a security vulnerability, please **do not** open a public GitHub issue.
Instead, report it privately via GitHub Security Advisories on this repository so we can coordinate a fix before disclosure.
