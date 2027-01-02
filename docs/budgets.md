# Per-key daily budgets

Dashboard-created API keys can carry a daily token budget, set at creation
or later in **API Keys**. Keys from the YAML config are unlimited.

- Usage counts provider-reported tokens per UTC day, persisted with the
  usage file.
- `0` means unlimited.
- Once spent, requests get `429` with code `budget_exceeded` until UTC
  midnight.
- Requests reserve an estimate (prompt size + `max_tokens`, default 1024)
  atomically before the upstream call and settle to actual tokens after,
  so parallel requests cannot collectively overshoot. A lone request may
  still cross the line once mid-flight; the next one is refused.
- Gemini embeddings count `usageMetadata` when present, else an estimate
  of about 4 characters per token. Other providers that report no usage
  contribute 0 tokens; nothing else is estimated.

The remaining budget is shown per key in the dashboard. See also the
[API reference](api-reference.md) for `PUT /admin/keys/{id}/budget`.
