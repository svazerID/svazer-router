# syntax=docker/dockerfile:1
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /svazer-router ./cmd/svazer-router

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /svazer-router /usr/local/bin/svazer-router
EXPOSE 8787
# Mount your config at /config/config.yaml and pass keys via environment.
ENTRYPOINT ["/usr/local/bin/svazer-router", "-config", "/config/config.yaml"]
