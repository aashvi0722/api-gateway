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
	docker compose --profile monitoring up --build

load: # make load API_KEY=gw_...
	docker compose run --rm -e API_KEY=$(API_KEY) load
