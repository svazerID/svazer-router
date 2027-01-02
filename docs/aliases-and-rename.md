# Aliases and rename

## Public model names

Public model names never carry the provider: a model is listed in
`GET /v1/models` and called by its alias when set, otherwise by its bare
id — `model-x`, never `provider-a/model-x`.

```yaml
providers:
  - name: dl
    base_url: "https://provider.example/v1"
    api_keys: ["${PROVIDER_API_KEY}"]
    models:
      - id: deepseek/deepseek-v4.1-flash-1214
        alias: deepseek-flash
```

Clients call `model: "deepseek-flash"`. The legacy
`dl/deepseek/deepseek-v4.1-flash-1214` route still resolves for backward
compatibility but is never listed.

Public names must be unique across the whole config and must not collide
with a combo name or a legacy route. The same bare id on two providers is
rejected until one of them gets an alias; validation names the conflicting
model. Aliases can also be set per model in the dashboard provider form,
and combo chains may use aliases.

## Rename

Providers and combos can be renamed from their dashboard edit forms.

- Renaming a provider rewrites chain entries written as `old/model` to
  `new/model`. Entries written as a public model name keep their form —
  the name clients call does not change.
- Base entries are hidden, not edited; base keys are kept by reference
  (`keep_keys_from`) and never copied into the overlay.
- Cooldowns, disabled keys, and health counters move to the new name.
- Renaming a combo hides the old name; clients must use the new combo
  name after saving.
- Names must be unique and use letters, digits, `- _ . :` only.
