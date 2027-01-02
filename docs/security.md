# Security

- Keys live in environment variables or a gitignored `.env`; never commit
  them. Generated first-run keys live in `<config>.keys.json` (mode
  `0600`); scrub the one-time startup log line after saving them.
- Dashboard edits live in `<config>.overlay.json` (mode `0600`) and may
  hold provider keys added in the dashboard. Treat it as a secret.
- The router speaks plain HTTP. Put it behind TLS (reverse proxy or
  tunnel) before exposing it beyond localhost — dashboard and admin
  endpoints included.
- Client keys and the admin key are separate and compared in constant
  time. The admin key must differ from every router key.
- Provider error messages are sanitized (keys redacted, length capped)
  before reaching clients, logs, or alerts.
- Upstream redirects are never followed, so custom headers cannot leak to
  another host. The provider test endpoint is admin-only.
- Request logs store metadata and token usage only — never prompts,
  responses, or keys.
- Pages are served with a strict nonce-based CSP, no external origins,
  and framing denied.
- Upstream requests honor `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY`.
- `auth.allow_no_auth` removes client authentication. Trusted networks
  only.

Security reports: see `SECURITY.md` in the repository.
