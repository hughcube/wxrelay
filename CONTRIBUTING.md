# Contributing to WxRelay

Thank you for your interest in contributing to **WxRelay**!

## Development Setup

Requirements:
- Go `>= 1.24`
- Node.js `>= 18` (for testing `skill/scripts/wxpush.mjs`)

Run tests locally:

```bash
go vet ./...
go test -v ./...
node --check skill/scripts/wxpush.mjs
```

## Guidelines

1. **Keep it minimal & dependency-light**: Avoid adding heavy frameworks or unnecessary third-party packages.
2. **Preserve zero-loss transparency**: Do not deserialize and re-marshal `/ilink/bot/*` payloads in ways that drop unknown fields.
3. **Never persist sensitive content**: Keep chat message bodies and uploaded files out of persistent storage.
4. **Conventional Commits**: Use `<type>(<scope>): <subject>` (e.g., `feat: ...`, `fix: ...`, `docs: ...`).
5. **Security first**: Never commit real tokens, secrets, private domains, or personal credentials.
