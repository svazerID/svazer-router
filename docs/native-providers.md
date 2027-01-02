# Native Anthropic and Gemini providers

Clients always speak the OpenAI format. A provider may speak a native
format instead:

```yaml
providers:
  - name: claude
    type: anthropic
    base_url: "https://api.anthropic.com/v1"
    api_keys: ["${ANTHROPIC_API_KEY}"]
    models: [claude-sonnet-4-5]

  - name: gemini
    type: gemini
    base_url: "https://generativelanguage.googleapis.com/v1beta"
    api_keys: ["${GEMINI_API_KEY}"]
    models: [gemini-2.5-flash]
```

The router translates chat requests — including streaming — to Anthropic
`/messages` or Gemini `generateContent` and back. Native providers join
combos, fallback, cooldowns, key rotation, and budgets like any other
provider.

## What is translated

- Text messages, system prompts, temperature and token limits.
- Tool calls: `tools`, `tool_choice`, assistant `tool_calls`, `tool`
  results, and streaming tool-call deltas, both ways.
- Images: `image_url` data URIs and http(s) URLs, both ways.

## Honest limitations

- Gemini has no tool-call ids, so the router synthesizes `call_<name>_<n>`
  ids.
- Gemini http(s) images are sent as `fileData` URIs, which some Gemini
  models only accept for supported file hosts. Data URIs are the portable
  path.
- Anthropic has no embeddings API, so Anthropic routes are skipped by
  [Embeddings](embeddings.md).
- Serving Anthropic-format **clients** (`/v1/messages` inbound) is not
  implemented; clients use the OpenAI format.
