# API Gateway

A small, self-hosted API gateway written in Go. Put it in front of your services
to get routing, rate limits shared between instances, and protection from failing
backends.

## Quick start

With Docker:

```sh
docker compose up --build
curl -i http://localhost:8080/api/v1/users/7
```

Without Docker, using Go 1.26 or newer:

```sh
go run ./cmd/demo-backend        # terminal 1, listens on :8081
go run ./cmd/gateway             # terminal 2, listens on :8080
```

Without Redis, each gateway instance keeps its own limits.

## How a request is handled

```mermaid
flowchart LR
    client([Client]) --> id[Request ID<br/>and log] --> route[Route] --> limit[Rate limit] --> size[Body size] --> breaker[Circuit<br/>breaker] --> backend([Backend])
    limit <--> redis[(Redis)]
```

Cheap checks come first, so unwanted requests never reach a backend.

| Situation | Response |
|---|---|
| Path contains `..`, encoded or not | 400 `invalid_path` |
| No matching route | 404 `route_not_found` |
| Client is over its limit | 429 `rate_limited`, with `Retry-After` |
| Body is too large | 413 `body_too_large` |
| Backend cannot be reached | 502 `backend_error` |
| Backend is too slow | 504 `backend_timeout` |
| Circuit breaker is open | 503 `backend_unavailable` |
| Redis is down and `on_failure` is `deny` | 503 `limiter_unavailable` |

## Configuration

Settings live in a YAML file, chosen with `-config` (default
`configs/gateway.yaml`). Unknown settings are rejected. Check a file with:

```sh
go run ./cmd/gateway -config configs/gateway.yaml -validate
```

| Setting | Default | Meaning |
|---|---|---|
| `server.listen` | `:8080` | Address to listen on |
| `server.read_header_timeout` | `5s` | Time allowed to send headers |
| `server.read_timeout` | `30s` | Time allowed to send the whole request |
| `server.write_timeout` | `60s` | Time allowed for the whole response |
| `server.idle_timeout` | `120s` | How long idle connections stay open |
| `server.max_body_bytes` | `10485760` | Largest request body |
| `server.trusted_proxies` | none | Networks whose `X-Forwarded-For` is believed |
| `server.drain_delay` | `0s` | Wait after `/readyz` starts failing before shutdown |
| `server.shutdown_timeout` | `20s` | Time allowed for active requests to finish |
| `redis.addr` | none | Redis address. Empty keeps limits in memory |
| `redis.tls` | `false` | Connect to Redis over TLS |
| `redis.timeout` | `100ms` | Longest wait for a rate limit decision |
| `redis.on_failure` | `local` | `local`: each instance limits alone. `deny`: refuse requests |
| `rate_limit.capacity` | `10` | Largest burst per client |
| `rate_limit.refill_per_second` | `2` | Sustained requests per second per client |
| `circuit_breaker.max_failures` | `3` | Failures in a row before opening |
| `circuit_breaker.cooldown` | `10s` | Wait before trying the backend again |
| `routes[].prefix` | required | Path prefix. The longest match wins |
| `routes[].target` | required | Backend URL. The full path is forwarded |
| `routes[].timeout` | `15s` | Longest wait for the backend to start responding |

Environment variables: `GATEWAY_LISTEN` and `REDIS_ADDR` override the file.
`REDIS_USERNAME` and `REDIS_PASSWORD` can only be set this way.

**Behind a load balancer**, set `server.trusted_proxies` to its network.
Otherwise all clients share the load balancer's address and one rate limit.

`GET /healthz` reports that the process is running. `GET /readyz` fails once
shutdown begins.

## Design decisions

- **Clients are identified by IP address.** Headers such as `X-User-ID` can be
  forged, so they are removed. IPv6 clients are grouped by /64 network.
- **A Redis outage does not take the gateway down.** Each instance falls back to
  its own limits, so with N instances the total limit is up to N times higher.
- **Clients cannot open a circuit breaker.** Disconnects and broken uploads are not
  counted as backend failures. Neither is a 500, which is usually one endpoint's bug.
- **Query strings are not logged**, because they can contain secrets.

## Project layout

```
cmd/gateway         starts and stops the server
cmd/demo-backend    example service
internal/gateway    request pipeline, routing and proxy
internal/ratelimit  Redis and in-memory limiters, and failover between them
internal/breaker    circuit breaker
internal/clientip   client address detection
internal/config     configuration loading and validation
```

## Development

```sh
make lint
make test                                   # skips the Redis tests
TEST_REDIS_ADDR=localhost:6379 make test    # erases Redis database 15
make load                                   # needs k6 and a running gateway
```

## Current limits

There is no authentication or TLS yet, so do not expose the gateway directly to
the internet. Run it behind a proxy that terminates TLS.
