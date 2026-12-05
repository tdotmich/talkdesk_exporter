package metrics

import (
	"log"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/tdotmich/talkdesk_exporter/internal/talkdesk"
)

// maxGroupsPerQuery caps grouped metric cardinality per query to protect Prometheus
// if a user accidentally points group_label at a high-cardinality field.
const maxGroupsPerQuery = 200

// QueryConfig tells the metrics collector how to expose one configured Live query.
type QueryConfig struct {
	Alias      string
	GroupLabel string
	Type       string // "" or "gauge" (default), or "counter" for monotonic daily totals
}

type counterState struct {
	initialized bool
	prevValue   float64
	prevDay     string // YYYY-MM-DD in UTC from event timestamp
}

// Metrics holds the Prometheus metrics for the exporter.
//
// Talkdesk pushes values to us on SSE streams. We keep the newest value of each query
// in memory. When Prometheus scrapes /metrics, it reads these values and never calls
// the Talkdesk API.
type Metrics struct {
	mu sync.Mutex

	queryValue            *prometheus.GaugeVec
	queryGroupedValue     *prometheus.GaugeVec
	queryCounterTotal     *prometheus.CounterVec
	queryRows             *prometheus.GaugeVec
	queryLastUpdate       *prometheus.GaugeVec
	streamConnected       prometheus.Gauge
	subscriptionConnected *prometheus.GaugeVec
	eventsTotal           *prometheus.CounterVec
	eventErrors           *prometheus.CounterVec
	streamErrorsTotal     *prometheus.CounterVec
	streamReconnectsTotal *prometheus.CounterVec

	// knownQueries holds the configured query aliases. We only make series for
	// these names, so unexpected data from the stream cannot add new series.
	knownQueries map[string]QueryConfig

	// hasScalarValue tracks queries that have emitted a scalar queryValue so we can
	// delete the stale series if Talkdesk later returns an empty, null, or non-numeric result.
	hasScalarValue map[string]bool

	// activeGroups tracks currently exported group labels per grouped query so groups
	// that disappear from Talkdesk results are pruned cleanly.
	activeGroups map[string]map[string]bool

	// counters tracks last observed daily total and date per type: counter query.
	counters map[string]counterState

	subConnected []bool
}

func New(registry prometheus.Registerer, queries []QueryConfig) *Metrics {
	subCount := (len(queries) + talkdesk.MaxQueriesPerSubscription - 1) / talkdesk.MaxQueriesPerSubscription
	if subCount < 1 {
		subCount = 1
	}

	exporterMetrics := &Metrics{
		knownQueries:   make(map[string]QueryConfig, len(queries)),
		hasScalarValue: make(map[string]bool, len(queries)),
		activeGroups:   make(map[string]map[string]bool),
		counters:       make(map[string]counterState),
		subConnected:   make([]bool, subCount),

		queryValue: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_query_value",
				Help: "Newest value of a single-number Talkdesk Live query.",
			},
			[]string{"query"},
		),

		queryGroupedValue: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_query_grouped_value",
				Help: "Newest value of a grouped Talkdesk Live query, split by the configured group_label.",
			},
			[]string{"query", "group"},
		),

		queryCounterTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "talkdesk_live_query_counter_total",
				Help: "Monotonic counter derived from daily-cumulative Talkdesk Live queries configured with type: counter.",
			},
			[]string{"query"},
		),

		// For a list query (for example a list of live contacts) the row count is the
		// useful number. We never export the rows, because they can contain personal data.
		queryRows: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_query_rows",
				Help: "Number of rows in the newest result of a Talkdesk Live query.",
			},
			[]string{"query"},
		),

		queryLastUpdate: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_query_last_update_timestamp_seconds",
				Help: "Unix time when Talkdesk calculated the newest value of the query.",
			},
			[]string{"query"},
		),

		streamConnected: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_stream_connected",
				Help: "1 when all Talkdesk Live subscription streams are connected, 0 when one or more are disconnected.",
			},
		),

		subscriptionConnected: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "talkdesk_live_subscription_connected",
				Help: "1 when this Talkdesk Live subscription stream is connected, 0 when it is not.",
			},
			[]string{"subscription"},
		),

		eventsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "talkdesk_live_stream_events_total",
				Help: "Number of result events received from the Talkdesk Live stream.",
			},
			[]string{"query"},
		),

		eventErrors: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "talkdesk_live_stream_event_errors_total",
				Help: "Number of result events whose result could not be parsed.",
			},
			[]string{"query"},
		),

		streamErrorsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "talkdesk_live_stream_errors_total",
				Help: "Number of server-side SSE error events received on a Talkdesk Live subscription stream.",
			},
			[]string{"subscription"},
		),

		streamReconnectsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: "talkdesk_live_stream_reconnects_total",
				Help: "Number of stream reconnect/retry attempts per Talkdesk Live subscription.",
			},
			[]string{"subscription"},
		),
	}

	registry.MustRegister(
		exporterMetrics.queryValue,
		exporterMetrics.queryGroupedValue,
		exporterMetrics.queryCounterTotal,
		exporterMetrics.queryRows,
		exporterMetrics.queryLastUpdate,
		exporterMetrics.streamConnected,
		exporterMetrics.subscriptionConnected,
		exporterMetrics.eventsTotal,
		exporterMetrics.eventErrors,
		exporterMetrics.streamErrorsTotal,
		exporterMetrics.streamReconnectsTotal,
	)

	// Start the counters at 0, so they show on /metrics before the first event
	// and rate() works from the start.
	for _, q := range queries {
		exporterMetrics.knownQueries[q.Alias] = q
		exporterMetrics.eventsTotal.WithLabelValues(q.Alias)
		exporterMetrics.eventErrors.WithLabelValues(q.Alias)
		if q.Type == "counter" {
			exporterMetrics.queryCounterTotal.WithLabelValues(q.Alias)
		}
	}

	for i := 0; i < subCount; i++ {
		subLabel := strconv.Itoa(i)
		exporterMetrics.subscriptionConnected.WithLabelValues(subLabel).Set(0)
		exporterMetrics.streamErrorsTotal.WithLabelValues(subLabel)
		exporterMetrics.streamReconnectsTotal.WithLabelValues(subLabel)
	}

	return exporterMetrics
}

// HandleEvent updates the metrics from one stream result event.
func (exporterMetrics *Metrics) HandleEvent(streamEvent *talkdesk.StreamEvent) {
	if streamEvent.Type != "result" && streamEvent.Type != "" && streamEvent.Type != "message" {
		log.Printf("Ignored Talkdesk Live event: type=%q", streamEvent.Type)

		return
	}

	// We set metadata.name to the query alias when we created the subscription.
	queryName := streamEvent.Data.Metadata.Name

	exporterMetrics.mu.Lock()
	defer exporterMetrics.mu.Unlock()

	queryCfg, known := exporterMetrics.knownQueries[queryName]
	if !known {
		log.Printf("Ignored Talkdesk Live result for an unknown query: %q", queryName)

		return
	}

	exporterMetrics.eventsTotal.WithLabelValues(queryName).Inc()

	rowCount, err := streamEvent.Data.RowCount()
	if err != nil {
		exporterMetrics.eventErrors.WithLabelValues(queryName).Inc()

		log.Printf("Skipped Talkdesk Live result: query=%s error=%v", queryName, err)

		return
	}

	exporterMetrics.queryRows.WithLabelValues(queryName).Set(float64(rowCount))

	// If the timestamp is missing or bad, use the time we received the event.
	updatedAt, err := streamEvent.Data.Metadata.Time()
	if err != nil {
		updatedAt = time.Now().UTC()
	}

	if queryCfg.GroupLabel != "" {
		exporterMetrics.updateGroupedLocked(queryName, queryCfg.GroupLabel, streamEvent.Data)
	} else {
		exporterMetrics.updateScalarLocked(queryName, queryCfg, streamEvent.Data, updatedAt)
	}

	exporterMetrics.queryLastUpdate.WithLabelValues(queryName).Set(float64(updatedAt.UnixMilli()) / 1000)
}

func (exporterMetrics *Metrics) updateScalarLocked(
	queryName string,
	queryCfg QueryConfig,
	data talkdesk.StreamEventData,
	updatedAt time.Time,
) {
	value, err := data.Value()
	if err == nil {
		exporterMetrics.hasScalarValue[queryName] = true
		exporterMetrics.queryValue.WithLabelValues(queryName).Set(value)

		if queryCfg.Type == "counter" {
			exporterMetrics.updateCounterLocked(queryName, value, updatedAt)
		}
		return
	}

	// If a scalar query previously had a value and now returns [], null, or a non-numeric value,
	// clear the old gauge so a stale value is never served alongside a fresh last_update timestamp.
	if exporterMetrics.hasScalarValue[queryName] {
		exporterMetrics.queryValue.DeleteLabelValues(queryName)
		exporterMetrics.hasScalarValue[queryName] = false
	}
}

func (exporterMetrics *Metrics) updateCounterLocked(queryName string, value float64, updatedAt time.Time) {
	if value < 0 {
		return
	}

	day := updatedAt.UTC().Format("2006-01-02")
	state := exporterMetrics.counters[queryName]

	if !state.initialized {
		// Record the first observed reading as the baseline so exporter restarts do not create artificial spikes.
		exporterMetrics.counters[queryName] = counterState{
			initialized: true,
			prevValue:   value,
			prevDay:     day,
		}
		return
	}

	var delta float64
	switch {
	case value >= state.prevValue:
		delta = value - state.prevValue

	case day != state.prevDay || value < state.prevValue/2:
		// Calendar day changed (midnight reset) or sharp drop indicating a counter reset:
		// count post-reset progress from 0.
		delta = value

	default:
		// Small dip within the same day (for example recount or out-of-order event):
		// do not treat as a reset, just update the baseline.
		delta = 0
	}

	if delta > 0 {
		exporterMetrics.queryCounterTotal.WithLabelValues(queryName).Add(delta)
	}

	exporterMetrics.counters[queryName] = counterState{
		initialized: true,
		prevValue:   value,
		prevDay:     day,
	}
}

func (exporterMetrics *Metrics) updateGroupedLocked(queryName string, groupLabel string, data talkdesk.StreamEventData) {
	grouped, err := data.GroupedValues(groupLabel)
	if err != nil {
		exporterMetrics.eventErrors.WithLabelValues(queryName).Inc()
		log.Printf("Skipped grouped Talkdesk Live result: query=%s group_label=%s error=%v", queryName, groupLabel, err)
		return
	}

	// Sort keys deterministically before enforcing maxGroupsPerQuery so series selection is stable.
	keys := make([]string, 0, len(grouped))
	for k := range grouped {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if len(keys) > maxGroupsPerQuery {
		log.Printf(
			"Truncated grouped Talkdesk Live result: query=%s group_label=%s groups=%d cap=%d",
			queryName,
			groupLabel,
			len(keys),
			maxGroupsPerQuery,
		)
		keys = keys[:maxGroupsPerQuery]
	}

	previous := exporterMetrics.activeGroups[queryName]
	current := make(map[string]bool, len(keys))

	for _, group := range keys {
		current[group] = true
		exporterMetrics.queryGroupedValue.WithLabelValues(queryName, group).Set(grouped[group])
	}

	for oldGroup := range previous {
		if !current[oldGroup] {
			exporterMetrics.queryGroupedValue.DeleteLabelValues(queryName, oldGroup)
		}
	}

	exporterMetrics.activeGroups[queryName] = current
}

// HandleConnectionChange updates both the per-subscription gauge and the aggregate stream gauge.
func (exporterMetrics *Metrics) HandleConnectionChange(subscriptionIndex int, connected bool) {
	exporterMetrics.mu.Lock()
	defer exporterMetrics.mu.Unlock()

	val := 0.0
	if connected {
		val = 1.0
	}

	exporterMetrics.subscriptionConnected.WithLabelValues(strconv.Itoa(subscriptionIndex)).Set(val)

	if subscriptionIndex >= 0 && subscriptionIndex < len(exporterMetrics.subConnected) {
		exporterMetrics.subConnected[subscriptionIndex] = connected
	}

	allConnected := true
	for _, isConn := range exporterMetrics.subConnected {
		if !isConn {
			allConnected = false
			break
		}
	}

	if allConnected {
		exporterMetrics.streamConnected.Set(1)
	} else {
		exporterMetrics.streamConnected.Set(0)
	}
}

// HandleReconnect increments the per-subscription stream reconnect counter.
func (exporterMetrics *Metrics) HandleReconnect(subscriptionIndex int) {
	exporterMetrics.streamReconnectsTotal.WithLabelValues(strconv.Itoa(subscriptionIndex)).Inc()
}

// HandleStreamError increments the per-subscription stream error counter.
func (exporterMetrics *Metrics) HandleStreamError(subscriptionIndex int, streamEvent *talkdesk.StreamEvent) {
	exporterMetrics.streamErrorsTotal.WithLabelValues(strconv.Itoa(subscriptionIndex)).Inc()
}
