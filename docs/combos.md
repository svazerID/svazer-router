# Combos and strategies

A combo is a virtual model backed by an ordered chain of routes:

```yaml
combos:
  "combo:utama":
    strategy: priority
    chain:
      - fast-x
      - model-z
      - provider-a/model-vision
```

Chain entries are public model names (alias or bare id). Legacy
`provider/model` entries still resolve but are never listed. An entry may
also be an object with `route`, `priority`, and `weight`:

```yaml
    chain:
      - route: fast-x
        priority: 1
        weight: 3
      - route: model-z
        priority: 2
```

## Strategies

- `priority` (default): try routes in order. Entries sharing a priority
  are ordered by health — recent failures, then latency — so a flaky route
  sinks within its tier and recovers on its own.
- `round_robin`: rotate the starting point across **all** routes,
  regardless of priority. Good for spreading rate-limit pressure; do not
  use it where order means "only as a last resort".
- `weighted`: pick the starting route by weight. A weight of `0` means
  inherit: chain entry, then provider weight, then `1`. Weight never
  disables a route; remove the entry to disable it.

## How fallback decides

| Upstream result | Router behaviour |
|---|---|
| 429 | Cooldown per `Retry-After` (capped 15m; otherwise 60s doubling, cap 15m, with jitter); try next key/route. |
| Quota / free-tier / sign-up error wall | Classified `quota_exhausted`, 15-minute cooldown, fallback. |
| 401 / 403 / 402 | Key disabled until its value changes; try another key, then next route. A clear model-not-found message wins, so a good key is not disabled over a wrong model name. |
| 404 / model-not-found | Route cools down for 1 hour; try next route. |
| 3xx redirect | Never followed; treated as transient, try next route. |
| 408 / 409 / 425 / 5xx / timeout / connection error | Cooldown 10s doubling, cap 5m; try next route. |
| 200 with error envelope, broken JSON, or no choices | Treated as failure; try next route. |
| Stream whose first data event is an error, `[DONE]`, non-JSON, or has no choices | Treated as failure; try next route. |
| 400 / 422 (other) | Returned to the client immediately; no fallback, route not penalized. |
| Everything failed | 429 with the smallest known wait if all failures were rate limits, otherwise 502 with a per-attempt summary. |

Once a stream has started sending tokens to the client, fallback is
impossible. The router buffers and checks the first SSE event before
committing, which covers providers that fail immediately; a break
mid-stream ends the stream and is logged.
