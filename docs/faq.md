# FAQ

## Is there a default admin or API key?

No shared default exists. Missing keys are generated per install on first
run, printed once, and stored beside the config. See
[Quickstart](quickstart.md).

## Can Antigravity use my combo as its model?

No. Antigravity is locked to Google models and has no custom endpoint.
[MCP](mcp.md) still adds router tools to it. Agents that accept an
OpenAI-compatible base URL (OpenCode, Hermes, Cline, Continue, and
similar) can think with a combo directly.

## Why is the provider name not in the model name?

Clients call public names: alias when set, otherwise the bare id. That
keeps client configs stable when providers are renamed or swapped. See
[Aliases and rename](aliases-and-rename.md).

## Does the dashboard rewrite my YAML?

No. Edits go to the overlay file; your YAML, comments, and `${ENV}`
references stay untouched. See [Dashboard](dashboard.md).

## Are prompts or keys logged?

No. Logs and request history hold metadata and token counts only.

## Can I log in with a ChatGPT or Claude subscription account?

No. OAuth/subscription-account proxying is intentionally out of scope;
the router works with plain API keys you supply.

## What is not built yet?

SQLite-backed request history, image/audio endpoints, and serving
Anthropic-format clients inbound. Native Anthropic/Gemini **providers**
are supported today.
