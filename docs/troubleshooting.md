# Troubleshooting

## The router refuses to start

Run `./bin/svazer-router -config config.yaml -check`. Common causes: a
missing `${ENV_VAR}`, an unknown field (typos are rejected), duplicate
provider or public model names, a combo chain naming a model that does
not exist, or a corrupt `<config>.keys.json` (startup fails loudly rather
than silently replacing your keys).

## 401 from the router

The client key is wrong or missing. Use a router key for `/v1/*` and the
admin key only for the dashboard and `/admin/*` — they are different keys
on purpose.

## 429 budget_exceeded

That dashboard key spent its daily token budget. Raise it in **API Keys**
or wait for UTC midnight. See [Budgets](budgets.md).

## Everything returns 429 or 502

All routes in the chain failed. Open the dashboard Overview: Attention
names disabled keys and cooling routes, and Request Logs shows the
per-attempt summary. 429 means every failure was a rate limit and the
response carries the smallest known wait; 502 means mixed failures.

## A provider key is disabled

401/403/402 disables a key until its value changes. Fix it in `.env`,
then reload (`POST /admin/reload`, the dashboard, or `SIGHUP`). Editing
the file also hot-reloads within seconds.

## A model name is rejected at startup

Public names must be unique. The same bare id on two providers needs an
[alias](aliases-and-rename.md) on one of them; the error names the model.

## Docker port does not answer

The default bind is loopback. Set `server.addr: "0.0.0.0:8787"` in the
mounted config. See [Quickstart](quickstart.md).

## Dashboard login keeps asking

Login persists in that browser until logout. A different browser, private
window, or cleared site data starts logged out. If the admin key was
regenerated, use the current one from the config or keys file.

## MCP client sees no tools

Check the command runs: `svazer-router mcp -config [path]` should wait on
stdin and log readiness to stderr. Write tools need `-admin` (stdio) or
the admin key (HTTP); without them only read/chat tools are listed.
