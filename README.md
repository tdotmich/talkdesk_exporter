# Talkdesk Exporter

[![CI](https://github.com/tdotmich/talkdesk_exporter/actions/workflows/ci.yml/badge.svg)](https://github.com/tdotmich/talkdesk_exporter/actions/workflows/ci.yml)

A Prometheus & OpenTelemetry-ready exporter for [Talkdesk Live](https://docs.talkdesk.com/docs/live-api).
It exposes your real-time contact centre metrics (arrived contacts, contacts in queue,
abandon rate, grouped queue breakdowns, and monotonic counters for daily totals) on a
`/metrics` endpoint for Prometheus, Grafana, or an OpenTelemetry Collector.

Talkdesk does not supply a Prometheus exporter. This project fills that gap.

> This is a community project. It is not made, supported or endorsed by Talkdesk.

## How it works

The exporter subscribes to your configured Talkdesk Live queries over Server-Sent Events
(SSE), automatically splitting more than 16 queries across multiple subscriptions (Talkdesk's
per-subscription limit). Talkdesk pushes new values every 5 to 60 seconds. The exporter keeps
the newest values in memory so scrapes never call the Talkdesk API.

If a stream drops or goes silent, the exporter cleans up the old subscription (best-effort)
and reconnects automatically with exponential backoff.

More detail: [docs/how-it-works.md](docs/how-it-works.md).

## What you need

1. A Talkdesk account with API access.
2. An OAuth client (client credentials grant) with these scopes:
   - `live-queries:read`
   - `live-subscriptions:read`
   - `live-subscriptions:write`

   See the Talkdesk docs: [API access](https://docs.talkdesk.com/docs/api-access)
   and [client credentials](https://docs.talkdesk.com/docs/client-credentials).
3. The names of the Live queries you want, for example `total_arrived_contacts`.
   At start-up the exporter logs all the query names on your account.

## Install

**Binary.** Download a release for Linux, macOS or Windows from the
[releases page](https://github.com/tdotmich/talkdesk_exporter/releases).

**Docker.**

```bash
docker run -d -p 10060:10060 -e TALKDESK_CLIENT_ID -e TALKDESK_CLIENT_SECRET -v "$PWD/talkdesk_exporter.yaml:/etc/talkdesk_exporter/talkdesk_exporter.yaml:ro" ghcr.io/tdotmich/talkdesk_exporter:latest
```

**From source** (Go 1.27.4 or later).

```bash
go install github.com/tdotmich/talkdesk_exporter/cmd/talkdesk_exporter@latest
```

## Configure

`talkdesk_exporter.yaml`:

```yaml
talkdesk:
  account_name: my-account
  region: uk # us, eu, ca or uk (auto-derives api_base_url and token_url)
  # Or override explicitly:
  # api_base_url: https://api.talkdeskapp.co.uk
  # token_url: https://my-account.talkdeskid.co.uk/oauth/token
  live_queries:
    # Plain query name (backward-compatible)
    - total_arrived_contacts

    # Structured entry: alias, params, filters, counter mode, or grouped dimension
    - query: total_abandoned_contacts
      alias: support_abandoned_contacts
      type: counter # exports monotonic talkdesk_live_query_counter_total (for daily-cumulative totals only)
      params:
        timespan: today
        timezone: Europe/London
      filters:
        - name: ring_groups
          operator: in
          values: ["support"]

    - query: contacts_in_queue_by_ring_group
      group_label: ring_group # opt-in allowlisted row key -> talkdesk_live_query_grouped_value
```

| Region | `api_base_url` | Default `token_url` |
|---|---|---|
| `us` | `https://api.talkdeskapp.com` | `https://<account_name>.talkdeskid.com/oauth/token` |
| `eu` | `https://api.talkdeskapp.eu` | `https://<account_name>.talkdeskid.eu/oauth/token` |
| `ca` | `https://api.talkdeskappca.com` | `https://<account_name>.talkdeskidca.com/oauth/token` |
| `uk` | `https://api.talkdeskapp.co.uk` | `https://<account_name>.talkdeskid.co.uk/oauth/token` |

When `token_url` is omitted, it is automatically derived from `region` or `api_base_url`.

Set credentials as environment variables (never put them in the YAML file):

```bash
export TALKDESK_CLIENT_ID=...
export TALKDESK_CLIENT_SECRET=...
```

Run:

```bash
talkdesk_exporter -config.file talkdesk_exporter.yaml
```

| Flag | Default | Description |
|---|---|---|
| `-config.file` | `talkdesk_exporter.yaml` | Path to the config file. |
| `-web.listen-address` | `:10060` | Address for `/metrics`. |
| `-web.config.file` | (none) | Turns on TLS and basic auth. See [examples/web-config.yml](examples/web-config.yml). |
| `-version` | | Prints the version. |

## Metrics

| Metric | Type | Description |
|---|---|---|
| `talkdesk_live_query_value{query}` | gauge | Newest value of a single-number query (cleared if Talkdesk sends `[]`, `null`, or a non-numeric value). |
| `talkdesk_live_query_counter_total{query}` | counter | Monotonic counter for daily-cumulative queries with `type: counter` (ignores small intra-day dips, handles midnight resets; do not use on rolling-window queries). |
| `talkdesk_live_query_grouped_value{query, group}` | gauge | Newest values for queries configured with `group_label` (capped at 200 groups per query; vanished groups are pruned). |
| `talkdesk_live_query_rows{query}` | gauge | Number of rows in the newest result. For a list query (for example `live_contacts_list`) this is the item count. |
| `talkdesk_live_query_last_update_timestamp_seconds{query}` | gauge | Unix time when Talkdesk calculated the result. |
| `talkdesk_live_stream_connected` | gauge | 1 when all subscription streams are connected, 0 when one or more are disconnected. |
| `talkdesk_live_subscription_connected{subscription}` | gauge | 1 when a specific subscription batch (0, 1, ...) is connected. |
| `talkdesk_live_stream_events_total{query}` | counter | Result events received. |
| `talkdesk_live_stream_event_errors_total{query}` | counter | Result events the exporter could not parse (including a misconfigured `group_label`). |
| `talkdesk_live_stream_errors_total{subscription}` | counter | Server-side `event:error` frames received on a subscription stream. |
| `talkdesk_live_stream_reconnects_total{subscription}` | counter | Number of SSE stream reconnect/retry attempts per subscription. |

The `query` label is the query `alias` (or query name when no alias is set).

List queries export only their row count. The exporter never exports raw list rows, because
they can contain personal data such as phone numbers.

## Use with Prometheus & OpenTelemetry

Add a Prometheus scrape job or use the OpenTelemetry Collector's `prometheus` receiver:
- [examples/prometheus.yml](examples/prometheus.yml)
- [examples/alerts.yml](examples/alerts.yml)
- [examples/otel-collector.yaml](examples/otel-collector.yaml)
- [examples/docker-compose.yml](examples/docker-compose.yml)

## Security

- Credentials come only from environment variables. The exporter never logs them, the access
  token, or the stream URL.
- `/metrics` contains business data. Use `-web.config.file` for TLS and basic auth, or keep
  the port on a private network.
- Grouped metric extraction is strictly opt-in per query (`group_label`) and capped at 200 groups per query. **Only point `group_label` at low-cardinality, non-PII dimensions** (such as `ring_group`, `queue`, or `status`)—never at fields containing personal data such as agent names or phone numbers.
- The Docker image is distroless and runs as a non-root user.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Development

```bash
go test -race ./...
```

The tests use fake Talkdesk servers. They do not need a Talkdesk account.

## License

[MIT](LICENSE)
