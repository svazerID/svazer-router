# Svazer Router

A small OpenAI-compatible LLM router with combo chains, automatic fallback,
rate-limit cooldowns, and API-key rotation. Point your client at one base URL
and one key; the router walks a chain of providers/models until one answers.

[![CI](https://github.com/svazerID/svazer-router/actions/workflows/ci.yml/badge.svg)](https://github.com/svazerID/svazer-router/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/svazerID/svazer-router)](https://github.com/svazerID/svazer-router/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-black.svg)](LICENSE)

This is my first Go project. It is built with the standard library plus a
single YAML dependency, and it is meant to stay small enough to read in an
afternoon.

Full documentation: [docs/](docs/index.md) in this repo, or `GET /docs`
on a running router.

## Why

Free and cheap LLM providers rate-limit (HTTP 429), go down, or return errors
hidden inside HTTP 200. A combo chain fixes that: when one route fails, the
next one is tried automatically, the failed route cools down, and your client
sees one clean answer.

## Features

- OpenAI-compatible `POST /v1/chat/completions` (streaming and
  non-streaming, tools and vision pass through untouched) and `GET /v1/models`.
- **Combos**: virtual models like `combo:utama` backed by an ordered chain of
  public model names (alias or bare id — the provider name is never part of a model name). Strategies: `priority`, `round_robin`, `weighted`.
- **Automatic fallback** on 429, 5xx, timeouts, connection errors, empty or
  error-bearing HTTP 200 replies, and streams whose first data event is an
  error, `[DONE]`, non-JSON, or missing choices. Upstream redirects are
  never followed. A genuine bad request (400/422) is returned as-is instead
  of being retried against every provider.
- **Cooldowns** per route+key with exponential backoff and jitter, honoring
  `Retry-After` (capped at 15 minutes). Rate-limited routes are skipped,
  not queued behind.
- **Key rotation**: multiple keys per provider; 401/403/402 disables a key
  until its value changes; local RPM and concurrency caps keep you under
  provider limits, and a full provider is skipped in favor of the next route.
- **Capability filter**: declare `vision`/`tools`/`json` per model and
  requests that need them only go to models that declare them.
- **Hot reload**: edit the config or `.env` and it applies within seconds
  (or via `POST /admin/reload` / `SIGHUP`). Fixing a key in `.env` plus a
  reload is enough, no restart; variables from the real environment still
  win over `.env`. A broken config never replaces a working one, and
  cooldown/health state survives reloads for routes that still exist.
- **Transparency**: responses carry `X-Router-Provider`, `X-Router-Model`,
  and `X-Router-Attempts`. JSON logs record metadata and token usage, never
  prompts or keys.
- Separate client keys and admin key, constant-time comparison, request body
  limits. No keys in the config? The router generates the missing ones on
  first run, prints them once, and stores them beside the config — there
  is no shared default key. `allow_no_auth` remains an explicit opt-in.
- **Native Anthropic and Gemini providers** (`type: anthropic|gemini`):
  chat, streaming, tools, and vision are translated to and from the
  OpenAI format, so native keys join the same combos and fallback chains.
- **Embeddings**: `POST /v1/embeddings` through the same combos
  (OpenAI-compatible and Gemini providers; Anthropic routes are skipped).
- **Dashboard** in the same binary: providers/combos CRUD with one-click
  presets (OpenRouter, Groq, DeepSeek, OpenAI, Anthropic, Gemini, Together,
  Mistral, Ollama), rename with chains following, model aliases, usage,
  API keys with per-key daily token budgets, request logs, and a chatbot
  Playground with safe markdown.
- **Health probes and alerts**: optional scheduled per-key probes, quota /
  sign-up errors cool down for 15 minutes, and per-route failure alerts to
  a generic webhook, Discord, or Telegram — once per outage, plus recovery.
- **Landing page** at `/`, black-and-white, same binary, no CDN.
- **MCP server** in the same binary: agents (Claude Code, Antigravity,
  Hermes, OpenCode, Cursor) call the combos and inspect the router as
  tools, over stdio or HTTP. See [MCP server](#mcp-server).

## Quickstart

Fastest: download a prebuilt binary for Linux, macOS or Windows
(amd64 + arm64) from the
[Releases](https://github.com/svazerID/svazer-router/releases) page
(SHA-256 checksums included), or pull the Docker image:

```sh
docker pull ghcr.io/svazerid/svazer-router:latest
```

You still need a config. Grab `config.example.yaml` and `.env.example`
from the repo, or clone it (building from source needs Go 1.23+):

```sh
git clone https://github.com/svazerID/svazer-router.git
cd svazer-router
cp config.example.yaml config.yaml
cp .env.example .env
```

Edit `.env` with your real keys and `config.yaml` with your providers'
base URLs and model names. Keys are referenced as `${ENV_VAR}` in the config;
the router fails fast if a referenced variable is missing.

Fastest start: you may delete the whole `auth:` section (or just one of
its keys). On first run the router generates the missing admin/router
key — 256-bit, `sr-admin-…` / `sr-…` — prints it **once** in the startup
log with a save warning, and stores it in `config.yaml.keys.json` beside
the config (mode `0600`, gitignored). Later starts and hot reloads read
that file and never print the keys again. Save them from the first log,
or set your own `auth.admin_key` / `auth.router_keys` instead; a config
that already has both never touches the keys file. A corrupt keys file
stops startup with a clear error rather than being silently replaced.
The directory beside the config must be writable for that first run;
with a read-only config mount (Docker), set both keys via env instead.

```sh
make build
./bin/svazer-router -config config.yaml -check   # validate only
./bin/svazer-router -config config.yaml          # serve on 127.0.0.1:8787
```

Then call it like any OpenAI-compatible API:

```sh
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer $ROUTER_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"combo:utama","messages":[{"role":"user","content":"hello"}]}'
```

Docker: the default `server.addr` binds loopback only (`127.0.0.1:8787`),
which is unreachable through a published container port. For Docker, set
the bind address explicitly in the config you mount:

```yaml
server:
  addr: "0.0.0.0:8787"
```

```sh
docker build -t svazer-router .  # or: docker pull ghcr.io/svazerid/svazer-router:latest
docker run --rm -p 8787:8787 --env-file .env \
  -v "$PWD/config.yaml:/config/config.yaml:ro" svazer-router
```

Binding `0.0.0.0` exposes the router on every interface the port is
published on, so keep strong router/admin keys and put TLS in front before
exposing it beyond your own machine. Outside Docker, the loopback default
is the safer choice.

## Configuration

See [`config.example.yaml`](config.example.yaml) for a commented example.

| Field | Meaning |
|---|---|
| `server.addr` | Listen address (default `127.0.0.1:8787`). Changing it needs a restart. |
| `server.max_body_mb` | Max client request body size (default 10, max 1024). |
| `auth.router_keys` | Keys clients use. Supports `${ENV_VAR}`. Empty (and no overlay key) = generated on first run into `<config>.keys.json`. |
| `auth.admin_key` | Key for the dashboard and `/admin/*`. Empty = generated on first run. Must differ from every router key. |
| `auth.allow_no_auth` | Run without client keys (admin key is still generated if unset). Trusted networks only. |
| `providers[].name` | Short name, no slashes. Internal only — never part of a public model name. |
| `providers[].base_url` | OpenAI-compatible base URL, e.g. `https://host/v1`. |
| `providers[].api_keys` | One or more keys, rotated automatically. Empty = no auth header (local servers). |
| `providers[].models` | Model ids, or `{id, alias, capabilities: [vision, tools, json]}`. `alias` is an optional unique call name (see Model aliases). |
| `providers[].rpm` | Local requests/minute cap per key (0 = unlimited). |
| `providers[].max_concurrent` | Local in-flight cap per key (0 = unlimited). |
| `providers[].timeout_seconds` | Per-attempt timeout; for streams, time to first event (default 120). |
| `providers[].stream_idle_timeout_seconds` | Max gap between stream chunks after the first event before a stalled stream is ended (default 120, max 3600). Resets on every chunk, so slow-but-progressing streams are never cut. |
| `providers[].weight` | Default weight for the `weighted` strategy. |
| `providers[].headers` | Extra headers sent upstream; values support `${ENV_VAR}`. |
| `combos.<name>.strategy` | `priority` (default), `round_robin`, or `weighted`. |
| `combos.<name>.chain` | Public model names (alias or bare id), or `{route, priority, weight}` objects. Legacy `provider/model` entries still resolve. Model ids may contain slashes. |

### Model aliases

A model may declare a unique `alias` — a short call name so clients never
fight over long or colliding upstream ids:

```yaml
providers:
  - name: dl
    models:
      - id: deepseek/deepseek-v4.1-flash-1214
        alias: deepseek-flash
```

Public model names never carry the provider: a model is listed and
called by its alias when set, otherwise by its bare id (`model-x`, not
`provider-a/model-x`). Clients call `model: "deepseek-flash"` above;
the legacy `dl/deepseek/deepseek-v4.1-flash-1214` route still resolves
for backward compatibility but is never listed. Public names must be
unique across the whole config and must not collide with a combo name —
the same bare id on two providers is rejected until one of them gets an
alias. Validation rejects conflicts and names the model. Aliases can
also be set per model in the dashboard provider form.

Entries that share a `priority` are ordered by health (recent failures, then
latency), so a flaky route sinks within its tier and recovers on its own.
Two strategy details worth knowing:

- `round_robin` rotates the starting point across **all** routes in the
  chain, regardless of `priority` — a lower-priority route will sometimes
  be tried first. That is the point (spreading rate-limit pressure), but do
  not use it for a chain where order means "only as a last resort".
- A `weight` of 0 means "inherit": the chain entry falls back to the
  provider's weight, then to 1. Weight never disables a route; remove the
  entry from the chain to disable it.

Native Anthropic and Gemini providers work too: set `type: anthropic`
(base URL like `https://api.anthropic.com/v1`) or `type: gemini`
(`https://generativelanguage.googleapis.com/v1beta`) on a provider and the
router translates OpenAI-format client requests — including streaming —
to `/messages` or `generateContent` and back. They join combos and
fallback like any other provider. Text, tool calls (`tools`,
`tool_choice`, assistant `tool_calls`, `tool` results, streaming tool-call
deltas) and images (`image_url` data URIs and http(s) URLs) are translated
both ways. Gemini has no tool-call ids, so the router synthesizes
`call_<name>_<n>` ids; Gemini http(s) images go as `fileData` URIs, which
some Gemini models only accept for supported file hosts — data URIs are
the portable path.

## How fallback decides

| Upstream result | Router behaviour |
|---|---|
| 429 | Cooldown per `Retry-After` (capped at 15m; or 60s doubling, cap 15m, with jitter); try next key/route. |
| 401 / 403 / 402 | Key disabled until its value changes (fix it in `.env` and reload); try another key, then next route. A clear model-not-found message wins over this, so a good key is not disabled over a wrong model name. |
| 404 / model-not-found | Route cools down for 1 hour; try next route. |
| 3xx redirect | Never followed (custom headers must not leak to another host); treated as transient, try next route. |
| 408 / 409 / 425 / 5xx / timeout / connection error | Cooldown 10s doubling, cap 5m; try next route. |
| 200 with error envelope, broken JSON, or no choices | Treated as failure; try next route. |
| Stream whose first data event is an error, `[DONE]`, non-JSON, or has no choices (including pings then EOF) | Treated as failure; try next route. |
| 400 / 422 (other) | Returned to the client immediately; no fallback, and the route is not penalized. |
| Everything failed | 429 with the smallest known wait from this chain (upstream `Retry-After`, local RPM window, or cooldown) if all failures were rate limits, otherwise 502 with a per-attempt summary. |

One honest limitation: once a stream has started sending tokens to the
client, fallback is impossible. The router buffers and checks the first SSE
event before committing, which covers providers that fail immediately; a
break mid-stream ends the stream and is logged. A provider that stalls
mid-stream is cut after `stream_idle_timeout_seconds` without a chunk
(default 120s), so it cannot hold the connection forever.

## Endpoints

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /` | none | Public landing page (see below). |
| `GET /docs` | none | Documentation (see [docs/](docs/index.md)). |
| `GET /dashboard` | admin key (in page) | Status dashboard (see below). |
| `GET /landing` | none | Redirects 301 to `/`. |
| `GET /health` | none | Liveness, version, config load time. |
| `GET /v1/models` | client key | Combos plus public model names (alias or bare id, never `provider/model`). |
| `POST /v1/chat/completions` | client key | Chat completions with fallback. |
| `POST /v1/embeddings` | client key | Embeddings through the same combos. |
| `POST /mcp` | client or admin key | MCP streamable-HTTP endpoint (see below). Admin key unlocks write tools. |
| `GET /admin/status` | admin key | Per-route cooldowns, counters, latency, tokens, per-key quota limits, and the last 100 finished requests (`recent_requests`). Key values are never shown; request logs store no prompt or response content. |
| `POST /admin/reload` | admin key | Reload config now. |
| `GET/POST /admin/providers`, `PUT/DELETE /admin/providers/{name}` | admin key | Provider CRUD. Keys are returned only as a count + masked tail. |
| `POST /admin/providers/test` | admin key | Fetch `{base_url}/models` server-side (10s, no redirects) to import model ids. |
| `GET/POST /admin/combos`, `PUT/DELETE /admin/combos/{name}` | admin key | Combo CRUD with route validation. |
| `GET /admin/usage` | admin key | Persisted usage aggregates: totals, per provider, model (public name), and combo, hourly 24h. |
| `POST /admin/playground` | admin key | One chat through the real routing path; returns content + answering provider, model, and attempts. |
| `GET/POST /admin/keys`, `DELETE /admin/keys/{id}` | admin key | Router API keys. A generated key is returned once; listings are masked. Base YAML keys cannot be revoked here. |
| `PUT /admin/keys/{id}/budget` | admin key | Per-key daily token budget. |
| `GET/PUT /admin/alerts` | admin key | Webhook alert settings. The stored URL is never returned. |

## Landing page

`GET /` serves a public landing page from the same binary, in an
editorial-terminal style: black-and-white, giant stacked typography,
hairline grid rows instead of cards, the real svazer logo
(`GET /logo.jpg`, embedded), and a full-bleed canvas of route streams
that branch around a red 429 node and merge again (vanilla canvas, no
library, no CDN). Sections: an animated terminal request log, feature
rows that invert on hover, code examples with sliding-underline tabs and
a copy action-swap, a full-bleed SVG usage chart (sample data, labelled
as such; Requests/Tokens toggle, crosshair tooltip), digit-roll stats,
and a hairline accordion FAQ. Motion patterns were reimplemented in
vanilla CSS/JS inspired by beUI, EvilCharts, and Transitions.dev — no
code, assets, or libraries copied or loaded. It holds no data and needs
no key; the dashboard lives at `/dashboard`, and `/landing`
redirects to `/`.

## Dashboard

Open `http://127.0.0.1:8787/dashboard` and enter your admin key — the
`auth.admin_key` from the config, or the `sr-admin-…` key printed once
in the first startup log. The
dashboard is a single page embedded in the binary — no CDN, no external
fonts, no build step, black-and-white. Sections: **Overview** (health,
Attention panel, provider health, latest requests), **Playground** (chatbot
through the real fallback path, markdown answers), **Providers** (add/edit/delete
with a Test & import models flow), **Combos** (create/edit chains with a
route builder), **Usage** (totals, hourly chart, per provider/model/combo
tables), **API Keys** (create/revoke client keys), and **Request Logs**
(last 100, in memory only). It refreshes every 5 seconds without
resetting open forms, and all confirmations are in-app modals.

### Dashboard edits and the overlay file

Dashboard changes never rewrite your YAML config — it holds `${ENV}`
references and comments, and rewriting it would leak resolved secrets.
Instead the router writes `<config>.overlay.json` beside the config
(mode `0600`, atomic tmp+rename): overlay providers/combos add or replace
same-named entries, overlay router keys are appended, and deleted lists
hide base entries. Every change is validated as a full config before it
is saved; a broken change is rejected and the running config keeps
serving. Editing a base provider with the key field left empty keeps its
base keys by reference (`keep_base_keys`) instead of copying them into
the overlay.

Providers and combos can be renamed from their edit forms. Renaming a
provider rewrites every combo chain entry written as `old/model` to
`new/model` (entries written as a public model name keep their form —
the name clients call does not change), hides the old base entry, and
keeps base keys by reference (`keep_keys_from`) without copying them.
Cooldowns, disabled keys, and health counters move to the new name.
Renaming a combo hides the old name the same way; clients must use the
new combo name after saving. Names must be unique and use letters,
digits, `- _ . :` only. Provider keys added in the dashboard live in the overlay
file, so treat it like a secret: it is gitignored and dockerignored.

Usage aggregates persist to `<config>.usage.json` (mode `0600`, throttled
atomic writes): counts and reported tokens only — never prompts,
responses, or keys. A provider that reports no usage contributes 0
tokens; nothing is estimated.

The admin key is kept in the browser's `localStorage` (so login survives
closing the tab, until you log out) and sent as a Bearer token to this router; it never appears in a URL. The page is
served with a strict nonce-based CSP. The generated router key shows in
API Keys with source `generated`; it cannot be revoked from the
dashboard — set `auth.router_keys` in the config to replace it.
Do not expose the dashboard beyond localhost without TLS in front of it
(reverse proxy or tunnel), exactly like the admin endpoints themselves.

Embeddings: `POST /v1/embeddings` routes through the same combos and
fallback (OpenAI `/embeddings`, Gemini `embedContent` translated;
Anthropic providers are skipped — no embeddings API).

## Health probes

`server.health_probe_seconds: 300` enables scheduled probes of every
provider's `/models` endpoint, once per API key. A failing key is
disabled (401/403/402) or cooled per route while healthy keys keep the
provider usable; per-key results show in the dashboard. Probe failures
count toward the alert threshold like real attempts —
so sickness is visible before a real request discovers it. Off by
default. Quota/free-tier/sign-up error walls are classified
`quota_exhausted` with a 15-minute cooldown and fallback, whatever HTTP
status they arrive with.

## Per-key daily budgets

Dashboard-created API keys can carry a daily token budget (set at creation
or later in API Keys). Usage counts provider-reported tokens per UTC day,
persisted with the usage file; once spent, requests get `429
budget_exceeded` until UTC midnight. `0` means unlimited. Requests
reserve an estimate (prompt size + `max_tokens`, default 1024) atomically
before the upstream call and settle to actual tokens after, so parallel
requests cannot collectively overshoot; a lone request may still cross
the line once mid-flight — the next one is refused. Gemini embeddings
count `usageMetadata` when present, else an estimate of ~4 chars/token.

## Alerts

Set `alerts.webhook_url` (or use the dashboard) and the router POSTs one
`provider_down` alert after a route (provider+model) fails
`min_consecutive_failures` (default 3) attempts in a row — one failure
never alerts — then one `provider_recovered` when that route succeeds
again. Anti-spam is per route: `cooldown_minutes` (default 60) spaces
outages of the same route, other routes alert independently. Formats: `generic` JSON, `discord` (`{"content": ...}`), and
`telegram` (`{"chat_id": ..., "text": ...}` to your bot's sendMessage URL).
Payloads carry provider/model/reason only, never keys or prompts.

## MCP server

The same binary is a [Model Context Protocol](https://modelcontextprotocol.io)
server, so coding agents can use your combos and inspect the router as
tools — no provider keys ever leave the router.

Tools: `chat` (through the real fallback path, returns answer +
provider/model/attempts; text only, no tools/vision — use
`/v1/chat/completions` for those), `list_models`, `status` (provider
health and cooldowns), `usage`, and `test_provider` (by name for every
caller; probing a new `base_url` is admin-only, since the router
fetches that URL server-side). Write tools `add_provider`, `add_combo`,
and `reload` are admin-only and off by default.

### stdio (Claude Code, Antigravity, Hermes, OpenCode, Cursor)

The client launches the binary; stdout is pure protocol, logs go to
stderr. Claude Code (`.mcp.json` or `claude mcp add`), Antigravity, and
Cursor use this shape:

```json
{
  "mcpServers": {
    "svazer-router": {
      "command": "svazer-router",
      "args": ["mcp", "-config", "[path to your config.yaml]"]
    }
  }
}
```

Hermes and OpenCode use the same command/args pair in their MCP config
(`mcp_servers` / `mcp` section respectively) — point them at
`svazer-router mcp -config [path to your config.yaml]`.

Add `-admin` to the args only if you want that agent to add
providers/combos, reload the config, or probe new providers by
`base_url`. Chat is authorized and billed as the first router key in
the config, so per-key budgets still apply. The stdio process also
watches the config and runs the scheduled health probes while the
client keeps it alive; if the config is missing keys, the first launch
generates them and prints them once to stderr, which lands in the MCP
client's log — save and scrub them, or set both keys beforehand.

### HTTP (remote agents)

The running server also answers MCP at `POST /mcp` (streamable HTTP, one
JSON-RPC message per POST). A Bearer router key is required; the admin
key additionally unlocks the write tools:

```sh
curl https://[your-router-host]/mcp \
  -H "Authorization: Bearer [your router or admin key]" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Implemented on the standard library only (initialize, ping, tools/list,
tools/call) — the project keeps its single YAML dependency.

## Security notes

- Keys live in environment variables or a gitignored `.env`; never commit
  them. Generated first-run keys live in `<config>.keys.json` (mode
  `0600`); it is gitignored and dockerignored — treat it like a secret
  and scrub the one-time startup log line after saving the keys. A
  `.dockerignore` keeps `.env`, local configs, and local state out
  of the Docker build context. Provider error messages are sanitized (keys
  redacted, length capped) before reaching clients or logs.
- The router speaks plain HTTP. Put it behind TLS (reverse proxy or tunnel)
  before exposing it beyond localhost.
- Upstream requests honor `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`.

## Roadmap

Done: combo routing with fallback/cooldowns/key rotation, dashboard CRUD
with presets and rename, model aliases, Playground, per-key budgets,
persisted usage, health probes, webhook alerts, native Anthropic/Gemini
translation, embeddings, first-run key generation, release binaries and
Docker image.

Next candidates: SQLite-backed request history, image/audio endpoints,
and serving Anthropic-format clients (`/v1/messages`) in addition to
OpenAI-format ones.

OAuth/subscription-account proxying (logging in with a ChatGPT or Claude
account) is intentionally out of scope; this router works with plain API
keys you supply.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Security reports:
[SECURITY.md](SECURITY.md).

## License

[MIT](LICENSE) © 2027 Alfi Syahrial

The svazer name and logo (`internal/router/logo.jpg`) are not covered by
the MIT license. Mega-type on the landing page uses glyph outlines from
Noto Sans Black, licensed under the SIL Open Font License 1.1.
