# API Gateway

A small, self-hosted API gateway written in Go. Put it in front of your services
to get API keys, shared rate limits, HTTPS, load balancing, protection from failing
backends, and live metrics.

## Quick start

With Docker, start two gateways behind a load balancer and create a key:

```sh
docker compose up --build --detach
docker compose run --rm keys create -name demo -routes "*"
```

The key is printed once. Wait 5 seconds for the gateway to pick it up, then:

```sh
curl -i -H "Authorization: Bearer YOUR_KEY" http://localhost:8080/api/v1/users/7
```

On Linux, add `--user "$(id -u)"` after `--rm`, so that the key file belongs to you.

Without Docker, using Go 1.26 or newer:

```sh
go run ./cmd/gateway keys create -name demo -routes "*"
go run ./cmd/demo-backend        # terminal 1, listens on :8081
go run ./cmd/gateway             # terminal 2, listens on :8080
```

Without Redis, each gateway instance keeps its own limits.

## Dashboard

```sh
docker compose --profile monitoring up --build --detach
```

Open http://localhost:3000 for traffic, response times, errors, usage per API key and
the health of every backend. It can only be reached from your own machine.

The gateway serves the numbers in Prometheus format at `/metrics`, on the separate
address `metrics.listen`. Keep that address private, because it shows client names.

## API keys

Every route needs a key unless it is marked `public: true`. Send it as
`Authorization: Bearer KEY`, or as `X-API-Key: KEY` when the backend needs its own
`Authorization` header.

```sh
gateway keys create -name mobile-app -routes /api/v1/users,/api/v1/orders \
    -days 90 -capacity 100 -refill 20
gateway keys list
gateway keys revoke KEY_ID
```

Changes reach running gateways within 5 seconds, without a restart. To replace a
key, create a new one with the same name, switch the client over, then revoke the
old one. When you run several gateways, give them all the same key file.

Backends receive the key's name in `X-Gateway-Client`, and never the key itself.

## HTTPS

```yaml
server:
  tls:
    cert_file: certs/fullchain.pem
    key_file: certs/privkey.pem
```

TLS 1.2 is the oldest version accepted. Renewed certificates, for example from
Let's Encrypt, are picked up without a restart. If a proxy in front of the gateway
handles HTTPS instead, set `server.trusted_proxies` to its network.

## How a request is handled

```mermaid
flowchart LR
    client([Client]) --> id[Request ID<br/>and log] --> route[Route] --> key[API key] --> limit[Rate limit] --> size[Body size] --> balance[Pick a<br/>backend] --> backend([Backends])
    backend -. safe retry .-> balance
    limit <--> redis[(Redis)]
```

Cheap checks come first, so unwanted requests never reach a backend.

| Situation | Response |
|---|---|
| Path contains `..`, encoded or not | 400 `invalid_path` |
| No matching route | 404 `route_not_found` |
| No API key, or not a valid one | 401 `missing_api_key` or `invalid_api_key` |
| The key does not cover this route | 403 `route_forbidden` |
| Client is over its limit | 429 `rate_limited`, with `Retry-After` |
| Body is too large | 413 `body_too_large` |
| Backend cannot be reached | 502 `backend_error` |
| Backend is too slow, not retried | 504 `backend_timeout` |
| No healthy backend is left | 503 `backend_unavailable` |
| Redis is down and `on_failure` is `deny` | 503 `limiter_unavailable` |

## Backends

```yaml
routes:
  - prefix: /api/v1/users
    targets:
      - http://users-1:8081
      - http://users-2:8081
    health_check:
      path: /healthz
```

Each request goes to the least busy backend. One that fails its health check twice in
a row, or fails several requests in a row, gets no traffic until it recovers.

A failed request is sent to another backend only when that cannot repeat its effects:

| What happened | GET, HEAD, OPTIONS | Other methods |
|---|---|---|
| Could not connect | Retried | Retried, since nothing was sent |
| Connection lost, or 502, 503, 504 | Retried | Not retried |
| Timeout | Not retried | Not retried |

Requests with a body are only retried when the connection could not be made.

## Scaling

Gateways share nothing but Redis and the key file, so you can add more at any time:

```sh
docker compose up --build --detach --scale gateway=3
```

Throughput with each gateway limited to 15% of one CPU core, behind nginx and sharing
one Redis (average of two runs, 30 connections):

| Gateways | Requests per second | Compared to one |
|---|---|---|
| 1 | 740 | 1.0x |
| 2 | 1,470 | 2.0x |
| 3 | 2,220 | 3.0x |

The limit is artificial, so that several gateways fit on a 2-core test machine. It
shows how throughput grows, not how fast a gateway can be. To measure your own setup:

```sh
docker compose run --rm keys create -name load -routes "*" -capacity 1000000 -refill 1000000
docker compose run --rm -e API_KEY=YOUR_KEY load
```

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
| `server.tls.cert_file`, `key_file` | none | Certificate and private key. Turns on HTTPS |
| `server.drain_delay` | `0s` | Wait after `/readyz` starts failing before shutdown |
| `server.shutdown_timeout` | `20s` | Time allowed for active requests to finish |
| `auth.keys_file` | none | Key file. Required unless every route is public |
| `redis.addr` | none | Redis address. Empty keeps limits in memory |
| `redis.tls` | `false` | Connect to Redis over TLS |
| `redis.timeout` | `100ms` | Longest wait for a rate limit decision |
| `redis.on_failure` | `local` | `local`: each instance limits alone. `deny`: refuse requests |
| `rate_limit.capacity` | `10` | Largest burst per key without its own limit, or per address on public routes |
| `rate_limit.refill_per_second` | `2` | Sustained requests per second, counted the same way |
| `metrics.listen` | none | Private address for `/metrics`. Empty turns it off |
| `circuit_breaker.max_failures` | `3` | Failures in a row before opening |
| `circuit_breaker.cooldown` | `10s` | Wait before trying the backend again |
| `routes[].prefix` | required | Path prefix. The longest match wins |
| `routes[].target` | | Backend URL. The full path is forwarded |
| `routes[].targets` | | Several backend URLs, instead of `target` |
| `routes[].retries` | `1` | How many other backends to try, from 0 to 5 |
| `routes[].health_check.path` | none | Path that answers 2xx when the backend is healthy |
| `routes[].health_check.interval`, `timeout` | `5s`, `2s` | How often to check, and how long to wait |
| `routes[].public` | `false` | Allow requests without an API key |
| `routes[].timeout` | `15s` | Longest wait for the backend to start responding |

Environment variables: `GATEWAY_LISTEN` and `REDIS_ADDR` override the file.
`REDIS_USERNAME` and `REDIS_PASSWORD` can only be set this way.

**Behind a load balancer**, set `server.trusted_proxies` to its network.
Otherwise all clients of public routes share the load balancer's address and one
rate limit.

`GET /healthz` reports that the process is running. `GET /readyz` fails once
shutdown begins.

## Design decisions

- **Only key hashes are stored.** A key holds 128 random bits, so a fast SHA-256 is
  enough. Slow password hashes are for secrets that people choose.
- **A broken key file does not lock everyone out.** The previous keys stay in use and
  an error is logged until the file is fixed.
- **Failed key attempts are rate limited by address**, and do not affect valid keys.
- **Identity headers from clients are removed.** `X-User-ID` and similar can be forged.
  Headers containing underscores are dropped too, as some frameworks treat
  `X_User_ID` as `X-User-ID`.
- **A Redis outage does not take the gateway down.** Each instance falls back to
  its own limits, so with N instances the total limit is up to N times higher.
- **Clients cannot open a circuit breaker.** Disconnects and broken uploads are not
  counted as backend failures. Neither is a 500, which is usually one endpoint's bug.
- **Metrics never use values chosen by clients as labels**, such as paths. Otherwise
  anyone could fill the memory by inventing new ones.
- **The metrics code is small and has no dependencies**, because the gateway only needs
  counters, histograms and gauges.
- **Query strings are not logged**, because they can contain secrets.

## Project layout

```
cmd/gateway         server and key management commands
cmd/demo-backend    example service
internal/gateway    request pipeline, routing and proxy
internal/upstream   load balancing, health checks and retries
internal/metrics    metrics in Prometheus format
internal/apikey     API key creation, storage and checking
internal/ratelimit  Redis and in-memory limiters, and failover between them
internal/breaker    circuit breaker
internal/clientip   client address detection
internal/config     configuration loading and validation
internal/reload     notices changed files while running
deploy/             load balancer, Prometheus and Grafana for the demo
```

## Development

```sh
make lint
make test                                   # skips the Redis tests
TEST_REDIS_ADDR=localhost:6379 make test    # erases Redis database 15
make load API_KEY=gw_...                    # needs the Docker demo running
```

## Current limits

- Redis is a single instance. If it fails, limits are no longer shared until it is back.
- Changing routes needs a restart.
- Certificates must be obtained separately, for example with certbot.
- API keys identify applications. There is no login for individual users.
