# Changelog

## 1.0.0

The first release.

- **AI gateway** with an OpenAI-compatible API: secret provider keys, budgets in tokens or
  money, cost tracking, and automatic switching between providers.
- **API keys** that are stored as hashes, with their own routes, limits and expiry dates.
  Changes take effect without a restart.
- **Rate limits and budgets shared** between any number of gateways through Redis.
- **Load balancing** with health checks, circuit breakers and safe retries.
- **HTTPS** with certificates that can be renewed without a restart.
- **Metrics** in Prometheus format, and a Grafana dashboard.
