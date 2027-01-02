# API reference

Client endpoints take a router key as `Authorization: Bearer [key]`.
Admin endpoints take the admin key the same way. Errors use the
OpenAI-style envelope `{"error": {"message": ..., "type": ..., "code": ...}}`.

## Public pages

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /` | none | Landing page. |
| `GET /docs` | none | This documentation. |
| `GET /dashboard` | admin key in page | Admin dashboard. |
| `GET /landing` | none | Redirects 301 to `/`. |
| `GET /health` | none | Liveness, version, config load time. |
| `GET /favicon.svg` | none | Favicon. |
| `GET /apple-touch-icon.png` | none | Apple touch icon. |
| `GET /og.png` | none | Social preview image. |
| `GET /logo.jpg` | none | Logo image. |

## Client API

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /v1/models` | router key | Combos plus public model names (alias or bare id). |
| `POST /v1/chat/completions` | router key | Chat completions, streaming and non-streaming, with fallback. |
| `POST /v1/embeddings` | router key | Embeddings through the same combos. See [Embeddings](embeddings.md). |
| `POST /mcp` | router or admin key | MCP streamable HTTP. See [MCP server](mcp.md). |
| `GET /mcp` | none | Returns 405; MCP here is POST-only. |

Chat responses carry `X-Router-Provider`, `X-Router-Model`, and
`X-Router-Attempts` headers.

```sh
curl http://127.0.0.1:8787/v1/models \
  -H "Authorization: Bearer [your router key]"
```

## Admin API

| Endpoint | Purpose |
|---|---|
| `GET /admin/status` | Route cooldowns, counters, latency, tokens, per-key limits, last 100 requests. Key values never shown. |
| `POST /admin/reload` | Reload config now. |
| `GET /admin/providers` | List providers; keys as count plus masked tail. |
| `POST /admin/providers` | Create a provider in the overlay. |
| `POST /admin/providers/test` | Fetch `{base_url}/models` server-side (10s, no redirects) to import model ids. |
| `PUT /admin/providers/{name}` | Update or rename a provider. |
| `DELETE /admin/providers/{name}` | Delete or hide a provider. |
| `GET /admin/combos` | List combos. |
| `POST /admin/combos` | Create a combo in the overlay. |
| `PUT /admin/combos/{name}` | Update or rename a combo. |
| `DELETE /admin/combos/{name}` | Delete or hide a combo. |
| `GET /admin/usage` | Persisted usage aggregates, hourly 24h. |
| `GET /admin/alerts` | Alert settings; the webhook URL is never returned. |
| `PUT /admin/alerts` | Update alert settings. |
| `POST /admin/playground` | One chat through the real routing path. |
| `GET /admin/keys` | List router keys, masked. |
| `POST /admin/keys` | Create a router key; returned once. |
| `DELETE /admin/keys/{id}` | Revoke a dashboard-created key. |
| `PUT /admin/keys/{id}/budget` | Set a per-key daily token budget. |
