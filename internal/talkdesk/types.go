package talkdesk

// MaxQueriesPerSubscription is Talkdesk's per-subscription limit.
// Queries beyond this limit are split across multiple subscriptions automatically.
const MaxQueriesPerSubscription = 16

type LiveQueriesResponse struct {
	Total    int                 `json:"total"`
	Count    int                 `json:"count"`
	Page     int                 `json:"page"`
	PerPage  int                 `json:"per_page"`
	Embedded LiveQueriesEmbedded `json:"_embedded"`
}

type LiveQueriesEmbedded struct {
	Queries []LiveQuery `json:"queries"`
}

type LiveQuery struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// QuerySpec is one configured Live query before its Talkdesk query ID is resolved.
type QuerySpec struct {
	Query      string
	Alias      string
	Params     map[string]any
	Filters    []map[string]any
	GroupLabel string
	Type       string
}

// ResolvedQuery links a QuerySpec to the Talkdesk Live query ID returned by GET /live-queries.
type ResolvedQuery struct {
	ID         string
	Name       string
	Alias      string
	Params     map[string]any
	Filters    []map[string]any
	GroupLabel string
	Type       string
}
