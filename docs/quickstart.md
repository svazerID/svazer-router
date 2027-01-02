# Quickstart

## Option 1: prebuilt binary

Download the binary for your OS and architecture from the
[Releases page](https://github.com/svazerID/svazer-router/releases)
(SHA-256 checksums are published beside the binaries), then grab
`config.example.yaml` and `.env.example` from the repository.

## Option 2: Docker

```sh
docker pull ghcr.io/svazerid/svazer-router:latest
```

Docker needs the bind address opened up in the mounted config, because the
default `127.0.0.1:8787` is unreachable through a published container port:

```yaml
server:
  addr: "0.0.0.0:8787"
```

```sh
docker run --rm -p 8787:8787 --env-file .env \
  -v "$PWD/config.yaml:/config/config.yaml:ro" \
  ghcr.io/svazerid/svazer-router:latest
```

Binding `0.0.0.0` exposes the router on every published interface. Keep
strong keys and put TLS in front before exposing it beyond your machine.
With a read-only config mount, set both auth keys via env — first-run key
generation needs a writable directory beside the config.

## Option 3: build from source

Needs Go 1.23 or newer.

```sh
git clone https://github.com/svazerID/svazer-router.git
cd svazer-router
cp config.example.yaml config.yaml
cp .env.example .env
make build
```

## Configure

Edit `.env` with your provider keys and `config.yaml` with provider base
URLs and model names. Keys are referenced as `${ENV_VAR}`; the router
refuses to start if a referenced variable is missing. See
[Configuration](configuration.md) for every field.

Fastest start: delete the whole `auth:` section. On first run the router
generates the missing admin and router keys (256-bit, `sr-admin-...` /
`sr-...`), prints them **once** in the startup log, and stores them in
`<config>.keys.json` beside the config with mode `0600`. Later starts read
that file and never print the keys again. There is no shared default key.

## Run and call

```sh
./bin/svazer-router -config config.yaml -check   # validate only
./bin/svazer-router -config config.yaml          # serve on 127.0.0.1:8787
```

```sh
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer [your router key]" \
  -H "Content-Type: application/json" \
  -d '{"model":"combo:utama","messages":[{"role":"user","content":"hello"}]}'
```

Open `http://127.0.0.1:8787/dashboard` for the [dashboard](dashboard.md),
and `http://127.0.0.1:8787/docs` for this documentation.
