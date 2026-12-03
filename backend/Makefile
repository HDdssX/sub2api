.PHONY: build generate test test-unit test-integration test-e2e test-codex-parity

ifeq ($(OS),Windows_NT)
# Git for Windows ships sh and the utilities used by the release version script.
GIT_SH = $(shell git var GIT_SHELL_PATH)
VERSION ?= $(or $(if $(GIT_SH),$(shell "$(GIT_SH)" -c "PATH=/usr/bin:$$PATH exec sh scripts/resolve-version.sh")),$(strip $(file <cmd/server/VERSION)))
EXEEXT := .exe
else
VERSION ?= $(shell ./scripts/resolve-version.sh)
endif
LDFLAGS ?= -s -w -X main.Version=$(VERSION)
CARGO ?= cargo
CARGO_TARGET_DIR ?= codex-transport/target

build: export CGO_ENABLED := 0
build:
	$(CARGO) install --path codex-transport --locked --force --no-track --root . --target-dir "$(CARGO_TARGET_DIR)"
	go build -ldflags="$(LDFLAGS)" -trimpath -o bin/server$(EXEEXT) ./cmd/server

# Build both binaries first, or point SUB2API_CODEX_TRANSPORT_BIN to the helper.
test-codex-parity: export SUB2API_CODEX_TRANSPORT_BIN := $(or $(SUB2API_CODEX_TRANSPORT_BIN),$(CURDIR)/bin/sub2api-codex-transport$(EXEEXT))
test-codex-parity:
	go test -v -count=1 -tags=codex_integration ./internal/repository -run "^TestCodexCLI(Model|Tool)?TrafficParity$$"

generate:
	go generate ./ent
	go generate ./cmd/server

test:
	go test ./...
	golangci-lint run ./...

test-unit:
	go test -tags=unit ./...

test-integration:
	go test -tags=integration ./...

test-e2e:
	./scripts/e2e-test.sh

test-e2e-local:
	go test -tags=e2e -v -timeout=300s ./internal/integration/...
