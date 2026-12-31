# Contributing

Thanks for helping improve Svazer Router. This is the author's first Go
project, so clear explanations in issues and pull requests are especially
welcome.

## Development

You need Go 1.23 or newer.

```sh
cp config.example.yaml config.yaml
cp .env.example .env   # fill in your own keys; never commit .env
make build
make test              # go test -race ./...
make vet
make fmt
```

## Ground rules

- Standard library first. The only external dependency is
  `gopkg.in/yaml.v3`; please open an issue before adding another.
- Every behaviour change needs a test. Upstream providers are mocked with
  `httptest` — tests must never call a real API or need a real key.
- Never log or return API keys or prompt content. Error messages from
  providers are sanitized before they reach clients or logs.
- Keep the config format backward compatible within a major version.

## Pull requests

1. Fork, branch, and make your change.
2. Run `make fmt`, `make vet`, and `make test`.
3. Describe what changed and why, and how you tested it.
