package talkdesk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

const (
	// requestTimeout applies to normal API calls. It does not apply to the stream,
	// because the stream connection stays open for hours.
	requestTimeout = 30 * time.Second

	// The Talkdesk API returns no more than 50 queries on each page.
	queriesPerPage = 50

	// maxQueryPages stops the page loop if the API ignores the page parameter.
	maxQueryPages = 100
)

// APIError represents an HTTP error response returned by Talkdesk.
type APIError struct {
	Operation  string
	StatusCode int
	Status     string
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s returned HTTP status %s: %s", e.Operation, e.Status, e.Body)
}

// IsPermanent reports whether retrying the exact same request will not succeed
// (for example bad credentials, missing scope, or invalid request payload).
func (e *APIError) IsPermanent() bool {
	return isPermanentStatus(e.StatusCode)
}

// IsPermanentError reports whether err is a non-retryable Talkdesk API or OAuth2
// client error (such as invalid client_id/client_secret or missing scopes).
func IsPermanentError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.IsPermanent()
	}

	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) && retrieveErr.Response != nil {
		return isPermanentStatus(retrieveErr.Response.StatusCode)
	}

	return false
}

func isPermanentStatus(statusCode int) bool {
	return statusCode >= 400 && statusCode < 500 && statusCode != http.StatusTooManyRequests && statusCode != http.StatusRequestTimeout
}

type Client struct {
	httpClient *http.Client
	baseAPIURL string
}

// NewClient returns a client that gets OAuth2 tokens with the client credentials grant.
// The oauth2 token source uses context.Background() so best-effort shutdown cleanup
// requests (which supply their own bounded context) still succeed if a token refreshes.
func NewClient(
	tokenURL string,
	clientID string,
	clientSecret string,
	baseAPIURL string,
) *Client {

	oauthConfig := clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     tokenURL,
		Scopes: []string{
			"live-queries:read",
			"live-subscriptions:read",
			"live-subscriptions:write",
		},
	}

	// Bound OAuth2 token requests with requestTimeout while keeping the token source independent
	// of the signal context so best-effort shutdown DELETE calls can still refresh if needed.
	tokenCtx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: requestTimeout})
	httpClient := oauthConfig.Client(tokenCtx)

	return &Client{
		httpClient: httpClient,
		baseAPIURL: baseAPIURL,
	}
}

// ListQueriesWithRetry lists Talkdesk Live queries, retrying transient network/5xx/429
// failures with exponential backoff while failing fast on permanent 4xx/OAuth errors.
func (client *Client) ListQueriesWithRetry(ctx context.Context) (*LiveQueriesResponse, error) {
	return client.listQueriesWithRetry(ctx, initialRetryDelay, maxRetryDelay)
}

func (client *Client) listQueriesWithRetry(
	ctx context.Context,
	initialDelay time.Duration,
	maxDelay time.Duration,
) (*LiveQueriesResponse, error) {
	retryDelay := initialDelay

	for {
		liveQueries, err := client.ListQueries(ctx)
		if err == nil {
			return liveQueries, nil
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		if IsPermanentError(err) {
			return nil, err
		}

		log.Printf("Could not list Talkdesk Live queries, retrying in %s: %v", retryDelay, err)

		if err := waitForRetry(ctx, jitterDelay(retryDelay)); err != nil {
			return nil, err
		}

		retryDelay = min(retryDelay*2, maxDelay)
	}
}

// ListQueries returns all the Live queries on the account. It reads each page until a page is not full
// or the reported total has been reached.
func (client *Client) ListQueries(ctx context.Context) (*LiveQueriesResponse, error) {
	allQueries := &LiveQueriesResponse{}

	for page := 1; page <= maxQueryPages; page++ {
		queriesPage, err := client.listQueriesPage(ctx, page)
		if err != nil {
			return nil, err
		}

		allQueries.Embedded.Queries = append(allQueries.Embedded.Queries, queriesPage.Embedded.Queries...)

		if len(queriesPage.Embedded.Queries) < queriesPerPage {
			break
		}

		if queriesPage.Total > 0 && len(allQueries.Embedded.Queries) >= queriesPage.Total {
			break
		}
	}

	allQueries.Count = len(allQueries.Embedded.Queries)
	allQueries.Total = len(allQueries.Embedded.Queries)

	return allQueries, nil
}

func (client *Client) listQueriesPage(ctx context.Context, page int) (*LiveQueriesResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	requestURL := fmt.Sprintf(
		"%s/live-queries?page=%d&per_page=%d",
		client.baseAPIURL,
		page,
		queriesPerPage,
	)

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		requestURL,
		nil,
	)

	if err != nil {
		return nil, fmt.Errorf("create live queries request: %w", err)
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("send live queries request: %w", err)
	}

	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, &APIError{
			Operation:  "list live queries",
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       readErrorBody(response),
		}
	}

	var liveQueries LiveQueriesResponse

	err = json.NewDecoder(response.Body).Decode(&liveQueries)
	if err != nil {
		return nil, fmt.Errorf("decode live queries response: %w", err)
	}

	return &liveQueries, nil
}

// readErrorBody returns the start of an error response. Talkdesk puts the reason for
// the error in the body (for example "Missing scope"), so we add it to the error message.
func readErrorBody(response *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil {
		return "(could not read response body)"
	}

	return string(body)
}
