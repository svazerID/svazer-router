GO ?= go
BIN := bin/svazer-router
VERSION ?= dev

.PHONY: build test vet fmt run check
build:
	mkdir -p bin
	$(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/svazer-router

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

run: build
	./$(BIN) -config config.yaml

check: build
	./$(BIN) -config config.yaml -check
