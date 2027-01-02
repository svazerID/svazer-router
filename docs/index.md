# Svazer Router documentation

Svazer Router is a small OpenAI-compatible LLM router. Point a client at one
base URL and one key; the router walks a chain of providers and models until
one answers, cooling down routes that rate-limit or fail.

## Start here

- [Quickstart](quickstart.md) — binary, Docker, or source, to first answer.
- [Configuration](configuration.md) — every config field.
- [Combos and strategies](combos.md) — chains, priority, round-robin, weighted.
- [Aliases and rename](aliases-and-rename.md) — public model names.
- [Native Anthropic and Gemini](native-providers.md) — non-OpenAI upstreams.
- [Dashboard](dashboard.md) — the admin UI in the same binary.
- [Budgets](budgets.md), [Alerts](alerts.md), [Health probes](health-probes.md)
- [Embeddings](embeddings.md)
- [MCP server](mcp.md) — Claude Code, Antigravity, Hermes, OpenCode, Cursor.
- [API reference](api-reference.md) — every endpoint.
- [Security](security.md), [Troubleshooting](troubleshooting.md), [FAQ](faq.md)

## The one idea

A **combo** is a virtual model such as `combo:utama` backed by an ordered
chain of routes. Clients call the combo; the router tries each route in turn,
skips routes in cooldown, rotates provider keys, and returns one clean
OpenAI-format answer with `X-Router-Provider`, `X-Router-Model`, and
`X-Router-Attempts` headers naming who actually answered.

Public model names never carry the provider name: a model is called by its
alias when set, otherwise by its bare id. See
[Aliases and rename](aliases-and-rename.md).
