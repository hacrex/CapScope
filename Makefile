export GOFLAGS ?= -mod=mod
VERSION := $(shell cat VERSION)
TAGS := sqlite_omit_load_extension fts5

.PHONY: build test run demo docker lint
build:
	CGO_ENABLED=1 go build -trimpath -tags "$(TAGS)" -ldflags "-X main.version=$(VERSION)" -o bin/capscope ./cmd/capscope

lint:
	golangci-lint run

test:
	node scripts/check-ui.js
	node --test tests/recorder.test.cjs
	go vet ./... && go test -race -count=1 -tags "$(TAGS)" ./...

# Run against the local Docker daemon with auth off (local testing only).
run:
	ALLOW_NO_AUTH=true DB_PATH=./data/capscope.db LISTEN=127.0.0.1:8080 go run -tags "$(TAGS)" ./cmd/capscope

# Synthetic exit-137 comparison, isolated from the local Docker socket and data.
demo:
	bash scripts/demo.sh

docker:
	docker build -t capscope:dev .
