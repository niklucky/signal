VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

# Load .env for local runs if present.
ifneq (,$(wildcard .env))
include .env
export
endif

.PHONY: build test test-db lint dev-db run-server run-agent docker

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/signal-server ./cmd/server
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/signal-agent ./cmd/agent

test:
	go test -race ./...

# Also runs database integration tests against the dev database.
test-db:
	SIGNAL_TEST_DATABASE_URL=postgres://signal:signal@127.0.0.1:5544/signal_test?sslmode=disable go test -race -p 1 ./...

lint:
	go vet ./...
	test -z "$$(gofmt -l .)"

dev-db:
	docker compose up -d --wait db
	docker compose exec db psql -U signal -tc "SELECT 1 FROM pg_database WHERE datname='signal_test'" | grep -q 1 || \
		docker compose exec db psql -U signal -c "CREATE DATABASE signal_test"

run-server:
	go run ./cmd/server

run-agent:
	go run ./cmd/agent

docker:
	docker build --target server -t signal-server:$(VERSION) --build-arg VERSION=$(VERSION) .
	docker build --target agent -t signal-agent:$(VERSION) --build-arg VERSION=$(VERSION) .
