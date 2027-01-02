# Health probes

```yaml
server:
  health_probe_seconds: 300
```

Probes are off by default. When enabled, every interval the router checks
each provider model-list endpoint once per API key. Probes never send chat
requests, so they do not burn tokens.

- A key answering 401/403/402 is disabled; other failures cool the route
  down while healthy keys keep the provider usable.
- A healthy key clears cooldown and re-enables itself.
- Per-key results show in the dashboard provider view, keys masked.
- Probe failures count toward the [alert](alerts.md) threshold like real
  attempts, so sickness is visible before a real request discovers it.

Quota, free-tier, and sign-up error walls are classified
`quota_exhausted` with a 15-minute cooldown and fallback, whatever HTTP
status they arrive with — including during normal chat traffic.
