# Dashboard

Open `http://127.0.0.1:8787/dashboard` and enter the admin key — the
`auth.admin_key` from the config, or the generated `sr-admin-...` key from
the first startup log. Login is permanent in that browser until you log
out; the key is kept in `localStorage`, sent only to this router, and never
appears in a URL.

The dashboard is one page embedded in the binary: no CDN, no external
fonts, no build step, black-and-white, strict nonce-based CSP. All
confirmations and dropdowns are in-app UI.

## Sections

- **Overview** — health, Attention panel, provider health, latest
  requests, and the alerts form.
- **Playground** — a chatbot through the real fallback path, with safe
  markdown answers. History lives in the tab only.
- **Providers** — add/edit/delete/rename, one-click presets (OpenRouter,
  Groq, DeepSeek, OpenAI, Anthropic, Gemini, Together, Mistral, Ollama),
  and **Test & import models**, which fetches the provider model list
  server-side so you pick real ids.
- **Combos** — create/edit/rename chains with a route builder.
- **Usage** — totals, hourly chart, per provider/model/combo tables.
- **API Keys** — create/revoke client keys, set daily budgets. A created
  key is shown once.
- **Request Logs** — the last 100 finished requests, in memory only.
  Prompts, responses, and keys are never stored.

It refreshes every 5 seconds without resetting open forms.

## Overlay file

Dashboard changes never rewrite your YAML — it holds `${ENV}` references
and comments, and rewriting it would leak resolved secrets. Instead the
router writes `<config>.overlay.json` beside the config (mode `0600`,
atomic write): overlay providers/combos add or replace same-named entries,
overlay router keys are appended, and deleted lists hide base entries.
Every change is validated as a full config before saving; a broken change
is rejected and the running config keeps serving.

Editing a base provider with the key field left empty keeps its base keys
by reference instead of copying them into the overlay. Provider keys added
in the dashboard do live in the overlay, so treat it like a secret.

Do not expose the dashboard beyond localhost without TLS in front of it.
