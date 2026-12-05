package talkdesk

import "fmt"

// ResolveLiveQueries maps each configured QuerySpec to its Talkdesk query ID.
// The same Talkdesk query may be requested multiple times as long as each entry
// has a distinct Alias (for example, the same metric filtered by two queues).
func ResolveLiveQueries(availableQueries *LiveQueriesResponse, requestedQueries []QuerySpec) ([]ResolvedQuery, error) {
	queryByName := make(map[string]LiveQuery, len(availableQueries.Embedded.Queries))

	for _, liveQuery := range availableQueries.Embedded.Queries {
		queryByName[liveQuery.Name] = liveQuery
	}

	resolvedQueries := make([]ResolvedQuery, 0, len(requestedQueries))
	aliasSeen := make(map[string]bool, len(requestedQueries))

	for _, spec := range requestedQueries {
		alias := spec.Alias
		if alias == "" {
			alias = spec.Query
		}

		if aliasSeen[alias] {
			return nil, fmt.Errorf("live query alias %q has been configured more than once", alias)
		}
		aliasSeen[alias] = true

		liveQuery, exists := queryByName[spec.Query]
		if !exists {
			return nil, fmt.Errorf("configured live query %q was not returned by Talkdesk", spec.Query)
		}

		resolvedQueries = append(resolvedQueries, ResolvedQuery{
			ID:         liveQuery.ID,
			Name:       liveQuery.Name,
			Alias:      alias,
			Params:     spec.Params,
			Filters:    spec.Filters,
			GroupLabel: spec.GroupLabel,
			Type:       spec.Type,
		})
	}

	return resolvedQueries, nil
}

// ChunkQueries splits queries into batches of at most maxPerBatch items so the exporter
// can subscribe to more than 16 metrics across multiple Talkdesk Live subscriptions.
func ChunkQueries(queries []ResolvedQuery, maxPerBatch int) [][]ResolvedQuery {
	if maxPerBatch <= 0 {
		maxPerBatch = MaxQueriesPerSubscription
	}

	if len(queries) == 0 {
		return nil
	}

	var batches [][]ResolvedQuery
	for start := 0; start < len(queries); start += maxPerBatch {
		end := min(start+maxPerBatch, len(queries))
		batches = append(batches, queries[start:end])
	}

	return batches
}
