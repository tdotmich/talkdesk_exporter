package talkdesk

import "testing"

func TestResolveLiveQueries(t *testing.T) {
	availableQueries := &LiveQueriesResponse{
		Embedded: LiveQueriesEmbedded{
			Queries: []LiveQuery{
				{ID: "query-001", Name: "total_arrived_contacts"},
				{ID: "query-002", Name: "contacts_in_queue"},
			},
		},
	}

	requested := []QuerySpec{
		{Query: "total_arrived_contacts", Alias: "support_arrived", Params: map[string]any{"timespan": "today"}},
		{Query: "total_arrived_contacts", Alias: "sales_arrived", Params: map[string]any{"timespan": "today"}},
	}

	resolvedQueries, err := ResolveLiveQueries(availableQueries, requested)
	if err != nil {
		t.Fatalf("ResolveLiveQueries returned an unexpected error: %v", err)
	}

	if len(resolvedQueries) != 2 {
		t.Fatalf("expected 2 resolved queries, got %d", len(resolvedQueries))
	}

	if resolvedQueries[0].ID != "query-001" || resolvedQueries[0].Alias != "support_arrived" {
		t.Errorf("unexpected first resolved query: %+v", resolvedQueries[0])
	}
	if resolvedQueries[1].ID != "query-001" || resolvedQueries[1].Alias != "sales_arrived" {
		t.Errorf("unexpected second resolved query: %+v", resolvedQueries[1])
	}
}

func TestResolveLiveQueriesUnknownQuery(t *testing.T) {
	availableQueries := &LiveQueriesResponse{
		Embedded: LiveQueriesEmbedded{
			Queries: []LiveQuery{{ID: "query-001", Name: "total_arrived_contacts"}},
		},
	}

	_, err := ResolveLiveQueries(availableQueries, []QuerySpec{{Query: "does_not_exist"}})
	if err == nil {
		t.Fatal("expected an error for an unknown query")
	}
}

func TestResolveLiveQueriesDuplicateAlias(t *testing.T) {
	availableQueries := &LiveQueriesResponse{
		Embedded: LiveQueriesEmbedded{
			Queries: []LiveQuery{{ID: "query-001", Name: "total_arrived_contacts"}},
		},
	}

	_, err := ResolveLiveQueries(availableQueries, []QuerySpec{
		{Query: "total_arrived_contacts"},
		{Query: "total_arrived_contacts"},
	})
	if err == nil {
		t.Fatal("expected an error for a duplicate alias")
	}
}

func TestChunkQueries(t *testing.T) {
	queries := make([]ResolvedQuery, 35)
	for i := range queries {
		queries[i] = ResolvedQuery{ID: "id"}
	}

	batches := ChunkQueries(queries, 16)
	if len(batches) != 3 {
		t.Fatalf("expected 3 batches, got %d", len(batches))
	}
	if len(batches[0]) != 16 || len(batches[1]) != 16 || len(batches[2]) != 3 {
		t.Errorf("unexpected batch sizes: %d, %d, %d", len(batches[0]), len(batches[1]), len(batches[2]))
	}
}
