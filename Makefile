.PHONY: all fmt fmt-check vet test check build build-cli db-up db-down sqlc

all: check build

fmt:
	gofmt -w .

fmt-check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	go vet ./...

test:
	go test -race ./...

check: fmt-check vet test

build:
	go build ./cmd/server
	go build ./cmd/benchmark
	$(MAKE) build-cli

build-cli:
	CGO_ENABLED=0 go build -o bin/termix ./cmd/termix

db-up:
	docker compose up -d --wait

db-down:
	docker compose down

sqlc:
	sqlc generate
