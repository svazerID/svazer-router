# Configuration

The config is one YAML file (default `config.yaml`, choose with `-config`).
Unknown fields are rejected, so typos fail fast. Values may reference
environment variables as `${ENV_VAR}`; a missing variable is a startup
error. A `.env` file beside the config is loaded automatically, and real
environment variables win over it. Edits hot-reload within seconds; a broken
config never replaces a working one.

Top-level sections: `server`, `auth`, `providers`, `combos`, `alerts`.

## server

| Field | Default | Meaning |
|---|---|---|
| `server.addr` | `127.0.0.1:8787` | Listen `host:port`. Changing it needs a restart. |
| `server.max_body_mb` | `10` (max `1024`) | Max client request body size in MB. |
| `server.health_probe_seconds` | `0` (off, max `86400`) | Scheduled provider probe interval. See [Health probes](health-probes.md). |

## auth

| Field | Meaning |
|---|---|
| `auth.router_keys` | Keys API clients use. Empty (and no dashboard key) means one is generated on first run into `<config>.keys.json`. |
| `auth.admin_key` | Key for the dashboard and `/admin/*`. Empty means generated on first run. Must differ from every router key. |
| `auth.allow_no_auth` | Run without client keys. Trusted networks only; the admin key is still generated if unset. |

## providers

At least one provider is required.

| Field | Default | Meaning |
|---|---|---|
| `providers[].name` | required | Short internal name, no slashes. Never part of a public model name. |
| `providers[].type` | `openai` | Wire format: `openai`, `anthropic`, or `gemini`. See [Native providers](native-providers.md). |
| `providers[].base_url` | required | `http(s)` base URL, no credentials, query, or fragment. |
| `providers[].api_keys` | empty = no auth header | One or more keys, rotated automatically. Empty suits local servers. |
| `providers[].models` | required | Model ids, or objects `{id, alias, capabilities}`. |
| `providers[].rpm` | `0` = unlimited | Local requests-per-minute cap per key. |
| `providers[].max_concurrent` | `0` = unlimited | Local in-flight cap per key. |
| `providers[].timeout_seconds` | `120` | Per-attempt timeout; for streams, time to first event. |
| `providers[].stream_idle_timeout_seconds` | `120` (max `3600`) | Max gap between stream chunks before a stalled stream is ended. Resets on every chunk. |
| `providers[].weight` | `0` = inherit | Default weight for the `weighted` strategy. |
| `providers[].headers` | none | Extra upstream headers; values support `${ENV_VAR}`. |

Model object fields: `id` (required), `alias` (optional unique call name,
see [Aliases and rename](aliases-and-rename.md)), and `capabilities`
(any of `vision`, `tools`, `json`). Requests that need a capability only
go to models that declare it; a model with no declared capabilities is
still tried for any request.

## combos

At least one combo is required. See [Combos and strategies](combos.md).

| Field | Meaning |
|---|---|
| `combos.<name>.strategy` | `priority` (default), `round_robin`, or `weighted`. |
| `combos.<name>.chain` | Public model names, or objects with `route`, `priority`, `weight`. Legacy `provider/model` entries still resolve. |

## alerts

See [Alerts](alerts.md).

| Field | Default | Meaning |
|---|---|---|
| `alerts.webhook_url` | empty = off | `http(s)` URL that receives down/recovered alerts. |
| `alerts.format` | `generic` | `generic`, `discord`, or `telegram`. |
| `alerts.telegram_chat_id` | empty | Telegram only. |
| `alerts.min_consecutive_failures` | `3` | Consecutive route failures before a down alert. |
| `alerts.cooldown_minutes` | `60` | Minimum spacing between outages of the same route. |

## Files beside the config

| File | Purpose |
|---|---|
| `<config>.keys.json` | Generated first-run keys, mode `0600`. Treat as a secret. |
| `<config>.overlay.json` | Dashboard edits, mode `0600`. May hold provider keys; treat as a secret. |
| `<config>.usage.json` | Usage aggregates and budgets, mode `0600`. Counts and tokens only. |
| `.env` | Environment values for `${ENV_VAR}` references. Never commit it. |

All of these are gitignored and dockerignored in the repository layout.
