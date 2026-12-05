# How it works

## Data flow

Talkdesk Live is **push**. Talkdesk sends new values on an open HTTP connection
(Server-Sent Events, SSE). Prometheus is **pull**. It asks `/metrics` for values every
scrape interval. The exporter connects the two:

```
                 1. GET    /live-queries              (find query IDs by name, retries transient errors)
                 2. POST   /live-subscriptions        (1 subscription per batch of <=16 queries)
 Talkdesk  <---- 3. GET    <stream URL>               (SSE stream stays open, handles ping/error/result)
                 4. DELETE /live-subscriptions/{id}   (best-effort cleanup on disconnect/shutdown)
    |
    |  event:result
    |  data:{"metadata":{"name":"<alias>",...},"result":[{"_value":12}]}
    v
 Exporter  ----> keeps newest gauges/grouped gauges/monotonic counters in memory
    ^
    |  GET /metrics (every scrape)
 Prometheus / OTel Collector
```

A scrape never calls the Talkdesk API. It only reads the in-memory Prometheus registry.

## Code layout

| File | What it does |
|---|---|
| `cmd/talkdesk_exporter/main.go` | Start-up. Starts `/metrics` first, resolves queries (retrying transient errors), runs subscription streams, handles graceful shutdown. |
| `internal/config/config.go` | Reads YAML (plain strings or structured query entries with `alias`, `params`, `filters`, `group_label`, `type`), derives regional `token_url`, reads secrets from env vars. |
| `internal/talkdesk/client.go` | OAuth2 client credentials HTTP client, paginated `ListQueries`, and `APIError` classification (permanent vs transient). |
| `internal/talkdesk/queries.go` | Resolves configured queries to Talkdesk IDs (allowing duplicate queries with distinct aliases) and chunks batches of <=16 queries. |
| `internal/talkdesk/subscriptions.go` | Creates subscriptions with `params`/`filters`/`metadata.name` and issues best-effort `DELETE` cleanup. |
| `internal/talkdesk/stream.go` | Manages concurrent SSE streams, exponential backoff, idle timeouts, `ping`/`error` handling, and token redaction in logs. |
| `internal/talkdesk/events.go` | Parses SSE frames, scalar values, row counts, and opt-in grouped values. |
| `internal/metrics/metrics.go` | Thread-safe Prometheus metrics: gauges, stale-value cleanup, grouped gauges with pruning, midnight-reset-aware monotonic counters, and stream health. |

## Key design decisions

- **Start `/metrics` before Talkdesk discovery.** If Talkdesk has an outage when the container starts, `/metrics` immediately reports `talkdesk_live_stream_connected 0` while retrying transient failures, instead of crash-looping silently. Permanent errors (bad config, unknown query, HTTP 401/403) still fail fast.
- **Automatic >16 query chunking.** Talkdesk limits a single subscription to 16 queries. The exporter chunks larger configs into multiple concurrent SSE subscriptions automatically.
- **Monotonic counters for daily resetting totals.** Setting `type: counter` on daily cumulative queries (like `total_arrived_contacts`) tracks deltas into `talkdesk_live_query_counter_total`, ignoring small intra-day dips while handling midnight resets without negative `delta()` spikes and mapping cleanly to OTel monotonic `Sum`.
- **Stale scalar value cleanup.** If a single-value query transitions to `[]`, `null`, or a non-numeric value, the previous gauge series is deleted so a frozen value is never served alongside a fresh `last_update` timestamp.
- **PII-conscious list and grouped queries.** List queries only expose row counts. Grouped queries require explicit `group_label` opt-in, cap series at 200 groups per query, and prune groups that vanish from newer payloads.
- **Regional token URL derivation.** `token_url` automatically matches `us`, `eu`, `ca`, or `uk` based on `region` or `api_base_url`.
- **No secrets in logs.** `removeURLFromError` redacts stream URLs containing subscription tokens before logging.

## Port

The default port is 10060.
