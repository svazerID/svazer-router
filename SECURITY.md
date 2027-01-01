# Security Policy

## Reporting a vulnerability

Please report security issues privately through GitHub Security Advisories
on this repository instead of opening a public issue. Include steps to
reproduce and the version you tested. You should get a first response within
a week.

## Operating notes

- API keys belong in environment variables or a gitignored `.env` file,
  never in `config.yaml` and never in git history.
- The router refuses to start without client keys unless
  `auth.allow_no_auth: true` is set explicitly. Only use that on a trusted
  local network.
- Keep the admin key different from client keys, or leave it empty to
  disable the admin endpoints.
- Put the router behind TLS (a reverse proxy or tunnel) before exposing it
  beyond localhost; it speaks plain HTTP itself.
- Logs contain request metadata (provider, model, status, latency, tokens)
  but never prompts or keys.
- The admin-only provider test endpoint fetches the base URL you give it,
  including localhost, so you can probe local model servers. It requires
  the admin key and does not follow redirects.
