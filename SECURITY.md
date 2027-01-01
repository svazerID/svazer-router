# Security Policy

## Reporting a vulnerability

Please report security issues privately through GitHub Security Advisories
on this repository instead of opening a public issue. Include steps to
reproduce and the version you tested. You should get a first response within
a week.

## Operating notes

- API keys belong in environment variables or a gitignored `.env` file,
  never in `config.yaml` and never in git history.
- If the config sets no client key and/or no admin key, the router
  generates the missing one on first run (256-bit, `sr-` / `sr-admin-`
  prefixed), prints it once in the startup log, and stores it in
  `<config>.keys.json` (mode `0600`, gitignored and dockerignored).
  Treat that file like a secret, and scrub the first-run log line once
  you have saved the keys. A corrupt keys file stops startup instead
  of being silently replaced. `auth.allow_no_auth: true` still runs
  without client keys; only use that on a trusted local network.
- Keep the admin key different from client keys.
- Put the router behind TLS (a reverse proxy or tunnel) before exposing it
  beyond localhost; it speaks plain HTTP itself.
- Logs contain request metadata (provider, model, status, latency, tokens)
  but never prompts or keys — with one exception: a key generated on
  first run is printed once so the operator can save it.
- The admin-only provider test endpoint fetches the base URL you give it,
  including localhost, so you can probe local model servers. It requires
  the admin key and does not follow redirects.
