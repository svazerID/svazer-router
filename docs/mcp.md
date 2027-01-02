# MCP server

The same binary is a [Model Context Protocol](https://modelcontextprotocol.io)
server, so coding agents can use your combos and inspect the router as
tools. No provider keys ever leave the router. MCP adds **tools** to an
agent; it does not replace the agent model. To make an agent think with a
combo, point its OpenAI-compatible base URL at the router instead.

## Tools

| Tool | Admin only | What it does |
|---|---|---|
| `chat` | no | Chat through the real fallback path; returns answer, provider, model, attempts, tokens. |
| `list_models` | no | Combos plus public model names. |
| `status` | no | Provider health and cooldowns. |
| `usage` | no | Usage aggregates. |
| `test_provider` | no | Check a provider by name using its stored keys. |
| `add_provider` | yes | Add a provider to the overlay. |
| `add_combo` | yes | Add a combo to the overlay. |
| `reload` | yes | Reload the config now. |

Write tools are off by default and never appear in `tools/list` without
admin access.

## stdio

The client launches the binary; stdout is pure protocol, logs go to
stderr. Claude Code, Antigravity, and Cursor use this shape:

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

Add `-admin` to the args only if that agent should add providers/combos or
reload the config. Chat is authorized and billed as the first router key
in the config, so per-key [budgets](budgets.md) still apply.

## HTTP

The running server also answers MCP at `POST /mcp` (streamable HTTP, one
JSON-RPC message per POST). A Bearer key is required; the admin key
additionally unlocks the write tools:

```sh
curl https://[your-router-host]/mcp \
  -H "Authorization: Bearer [your router or admin key]" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Without a key the endpoint returns 401. Implemented on the standard
library only (initialize, ping, tools/list, tools/call) — the project
keeps its single YAML dependency.
