# Embeddings

`POST /v1/embeddings` routes through the same combos, fallback, cooldowns,
key rotation, and budgets as chat:

```sh
curl http://127.0.0.1:8787/v1/embeddings \
  -H "Authorization: Bearer [your router key]" \
  -H "Content-Type: application/json" \
  -d '{"model":"combo:utama","input":"hello world"}'
```

- OpenAI-compatible providers receive `/embeddings` unchanged.
- Gemini providers are translated to `embedContent` and back; token usage
  counts `usageMetadata` when present, else an estimate.
- Anthropic providers are skipped — Anthropic has no embeddings API.
- A combo whose routes are all Anthropic returns an error naming that.
