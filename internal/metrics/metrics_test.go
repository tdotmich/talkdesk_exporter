package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/tdotmich/talkdesk_exporter/internal/talkdesk"
)

func newResultEvent(queryName string, result string) *talkdesk.StreamEvent {
	return newResultEventAt(queryName, "2020-11-13T18:17:43.5Z", result)
}

func newResultEventAt(queryName string, timestamp string, result string) *talkdesk.StreamEvent {
	return &talkdesk.StreamEvent{
		Type: "result",
		Data: talkdesk.StreamEventData{
			Metadata: talkdesk.StreamEventMetaData{
				Name:      queryName,
				Timestamp: timestamp,
			},
			Result: []byte(result),
		},
	}
}

func TestHandleEventSetsGauges(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{
		{Alias: "total_arrived_contacts"},
		{Alias: "live_contacts_list"},
	})

	exporterMetrics.HandleEvent(newResultEvent("total_arrived_contacts", `[{"_value":42}]`))

	value := testutil.ToFloat64(exporterMetrics.queryValue.WithLabelValues("total_arrived_contacts"))
	if value != 42 {
		t.Errorf("expected value 42, got %v", value)
	}

	lastUpdate := testutil.ToFloat64(exporterMetrics.queryLastUpdate.WithLabelValues("total_arrived_contacts"))
	if lastUpdate != 1605291463.5 {
		t.Errorf("expected timestamp 1605291463.5, got %v", lastUpdate)
	}

	events := testutil.ToFloat64(exporterMetrics.eventsTotal.WithLabelValues("total_arrived_contacts"))
	if events != 1 {
		t.Errorf("expected 1 event, got %v", events)
	}

	rows := testutil.ToFloat64(exporterMetrics.queryRows.WithLabelValues("total_arrived_contacts"))
	if rows != 1 {
		t.Errorf("expected 1 row, got %v", rows)
	}
}

func TestHandleEventClearsStaleScalarValueOnEmptyNullOrNonNumeric(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{{Alias: "contacts_in_queue"}})

	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[{"_value":5}]`))
	if testutil.CollectAndCount(exporterMetrics.queryValue) != 1 {
		t.Fatalf("expected 1 scalar series")
	}

	// Empty list clears stale scalar series.
	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[]`))
	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Errorf("expected stale scalar series to be cleared on empty result")
	}

	// Null value clears stale scalar series.
	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[{"_value":3}]`))
	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[{"_value":null}]`))
	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Errorf("expected stale scalar series to be cleared on null value")
	}

	// Non-numeric value also clears stale scalar series.
	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[{"_value":4}]`))
	exporterMetrics.HandleEvent(newResultEvent("contacts_in_queue", `[{"_value":"N/A"}]`))
	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Errorf("expected stale scalar series to be cleared on non-numeric value")
	}
}

func TestHandleEventCounterHandlesIncreasesDipsAndMidnightReset(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{
		{Alias: "total_arrived_contacts", Type: "counter"},
	})

	// First reading establishes baseline (no artificial restart spike).
	exporterMetrics.HandleEvent(newResultEventAt("total_arrived_contacts", "2026-12-05T10:00:00Z", `[{"_value":100}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryCounterTotal.WithLabelValues("total_arrived_contacts")); got != 0 {
		t.Fatalf("expected baseline counter 0, got %v", got)
	}

	// Normal increase during the day (+7).
	exporterMetrics.HandleEvent(newResultEventAt("total_arrived_contacts", "2026-12-05T10:05:00Z", `[{"_value":107}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryCounterTotal.WithLabelValues("total_arrived_contacts")); got != 7 {
		t.Fatalf("expected counter 7, got %v", got)
	}

	// Small same-day dip (107 -> 105, e.g. recount or out-of-order event) must NOT trigger a fake reset spike!
	exporterMetrics.HandleEvent(newResultEventAt("total_arrived_contacts", "2026-12-05T10:06:00Z", `[{"_value":105}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryCounterTotal.WithLabelValues("total_arrived_contacts")); got != 7 {
		t.Fatalf("expected small dip to leave counter at 7, got %v", got)
	}

	// Negative value is ignored safely without panicking.
	exporterMetrics.HandleEvent(newResultEventAt("total_arrived_contacts", "2026-12-05T10:07:00Z", `[{"_value":-1}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryCounterTotal.WithLabelValues("total_arrived_contacts")); got != 7 {
		t.Fatalf("expected negative value to leave counter at 7, got %v", got)
	}

	// Midnight reset on new UTC day: drops from 105 to 3 -> adds 3.
	exporterMetrics.HandleEvent(newResultEventAt("total_arrived_contacts", "2026-12-06T00:01:00Z", `[{"_value":3}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryCounterTotal.WithLabelValues("total_arrived_contacts")); got != 10 {
		t.Fatalf("expected counter 10 after midnight reset, got %v", got)
	}
}

func TestHandleEventGroupedQueryPruningAndErrors(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{
		{Alias: "queue_depth", GroupLabel: "ring_group"},
	})

	exporterMetrics.HandleEvent(newResultEvent("queue_depth", `[{"ring_group":"sales","_value":4},{"ring_group":"support","_value":2}]`))
	if got := testutil.ToFloat64(exporterMetrics.queryGroupedValue.WithLabelValues("queue_depth", "sales")); got != 4 {
		t.Errorf("expected sales=4, got %v", got)
	}
	if testutil.CollectAndCount(exporterMetrics.queryGroupedValue) != 2 {
		t.Fatalf("expected 2 grouped series")
	}

	// "sales" disappears in the next update and must be pruned.
	exporterMetrics.HandleEvent(newResultEvent("queue_depth", `[{"ring_group":"support","_value":5}]`))
	if testutil.CollectAndCount(exporterMetrics.queryGroupedValue) != 1 {
		t.Errorf("expected vanished group to be pruned, got %d series", testutil.CollectAndCount(exporterMetrics.queryGroupedValue))
	}

	// Wrong group_label (rows exist, zero groups match) must count an event error and not silently prune.
	exporterMetrics.HandleEvent(newResultEvent("queue_depth", `[{"wrong_field":"support","_value":9}]`))
	if got := testutil.ToFloat64(exporterMetrics.eventErrors.WithLabelValues("queue_depth")); got != 1 {
		t.Errorf("expected 1 event error when group_label matches no rows, got %v", got)
	}
}

func TestHandleEventListQuerySetsRowCount(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{
		{Alias: "total_arrived_contacts"},
		{Alias: "live_contacts_list"},
	})

	exporterMetrics.HandleEvent(newResultEvent(
		"live_contacts_list",
		`[{"contact_id":"c1","phone_number":"+441234567890"},{"contact_id":"c2"},{"contact_id":"c3"}]`,
	))

	rows := testutil.ToFloat64(exporterMetrics.queryRows.WithLabelValues("live_contacts_list"))
	if rows != 3 {
		t.Errorf("expected 3 rows, got %v", rows)
	}

	if testutil.ToFloat64(exporterMetrics.eventErrors.WithLabelValues("live_contacts_list")) != 0 {
		t.Error("expected 0 event errors for list query")
	}

	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Error("expected no talkdesk_live_query_value series")
	}

	if testutil.CollectAndCount(exporterMetrics.queryLastUpdate) != 1 {
		t.Error("expected a talkdesk_live_query_last_update_timestamp_seconds series")
	}
}

func TestHandleEventEmptyListSetsZeroRows(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{{Alias: "live_contacts_list"}})

	exporterMetrics.HandleEvent(newResultEvent("live_contacts_list", `[{"contact_id":"c1"}]`))
	exporterMetrics.HandleEvent(newResultEvent("live_contacts_list", `[]`))

	rows := testutil.ToFloat64(exporterMetrics.queryRows.WithLabelValues("live_contacts_list"))
	if rows != 0 {
		t.Errorf("expected 0 rows after an empty list, got %v", rows)
	}
}

func TestHandleEventCountsBadResults(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{{Alias: "total_arrived_contacts"}})

	exporterMetrics.HandleEvent(newResultEvent("total_arrived_contacts", `"not a list"`))

	if testutil.ToFloat64(exporterMetrics.eventErrors.WithLabelValues("total_arrived_contacts")) != 1 {
		t.Error("expected 1 event error")
	}
	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Error("expected no talkdesk_live_query_value series")
	}
	if testutil.CollectAndCount(exporterMetrics.queryRows) != 0 {
		t.Error("expected no talkdesk_live_query_rows series")
	}
}

func TestHandleConnectionChangeMultiSubscription(t *testing.T) {
	queries := make([]QueryConfig, 17)
	for i := range queries {
		queries[i] = QueryConfig{Alias: "q" + string(rune('a'+i))}
	}

	exporterMetrics := New(prometheus.NewRegistry(), queries)

	exporterMetrics.HandleConnectionChange(0, true)
	if testutil.ToFloat64(exporterMetrics.streamConnected) != 0 {
		t.Error("expected aggregate streamConnected=0 while subscription 1 is disconnected")
	}

	exporterMetrics.HandleConnectionChange(1, true)
	if testutil.ToFloat64(exporterMetrics.streamConnected) != 1 {
		t.Error("expected aggregate streamConnected=1 when all subscriptions are connected")
	}

	exporterMetrics.HandleReconnect(1)
	exporterMetrics.HandleStreamError(1, &talkdesk.StreamEvent{Type: "error", RawData: "oops"})

	if testutil.ToFloat64(exporterMetrics.streamReconnectsTotal.WithLabelValues("1")) != 1 {
		t.Error("expected reconnects=1 for subscription 1")
	}
	if testutil.ToFloat64(exporterMetrics.streamErrorsTotal.WithLabelValues("1")) != 1 {
		t.Error("expected streamErrors=1 for subscription 1")
	}
}

func TestHandleEventIgnoresUnknownQueries(t *testing.T) {
	exporterMetrics := New(prometheus.NewRegistry(), []QueryConfig{{Alias: "total_arrived_contacts"}})

	exporterMetrics.HandleEvent(newResultEvent("not_in_the_config", `[{"_value":1}]`))

	if testutil.CollectAndCount(exporterMetrics.queryValue) != 0 {
		t.Error("expected no series for a query that is not in the config")
	}
}
