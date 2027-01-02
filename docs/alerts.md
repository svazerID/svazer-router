# Alerts

Set `alerts.webhook_url` in the config or use the dashboard Overview form:

```yaml
alerts:
  webhook_url: "https://discord.com/api/webhooks/[your webhook]"
  format: discord
  min_consecutive_failures: 3
  cooldown_minutes: 60
```

The router POSTs one `provider_down` alert after a route (provider+model)
fails `min_consecutive_failures` attempts in a row — one failure never
alerts — then one `provider_recovered` when that route succeeds again.
Anti-spam is per route: `cooldown_minutes` spaces outages of the same
route; other routes alert independently. Health-probe failures count
toward the same threshold.

## Formats

| Format | Payload |
|---|---|
| `generic` | JSON with event, provider, model, reason, and a sanitized message. |
| `discord` | `{"content": "..."}` to a Discord webhook URL. |
| `telegram` | `{"chat_id": "...", "text": "..."}` to your bot sendMessage URL; set `alerts.telegram_chat_id`. |

Payloads never carry keys or prompts; provider error text is sanitized
(keys redacted, length capped). The stored webhook URL is never returned
by the admin API — it can contain a bot token — only whether one is set.
Redirects from the webhook endpoint are not followed.
