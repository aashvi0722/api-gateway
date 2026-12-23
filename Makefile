.PHONY: build test lint run demo load

build:
	go build -trimpath -o bin/ ./cmd/...

# Set TEST_REDIS_ADDR=localhost:6379 to include the Redis tests.
test:
	go test -race -cover ./...

lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go vet ./...

run: build
	./bin/gateway

demo:
	docker compose up --build

load:
	k6 run loadtest/loadtest.js
