package talkdesk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type CreateSubscriptionRequest struct {
	Queries []SubscriptionQuery `json:"queries"`
}

type SubscriptionQuery struct {
	ID       string               `json:"id"`
	Metadata SubscriptionMetadata `json:"metadata"`
	Params   map[string]any       `json:"params"`
	Filters  []map[string]any     `json:"filters,omitempty"`
}

// SubscriptionMetadata is returned to us in every stream event for the query.
// We put the query alias here, so each event tells us which configured query it belongs to.
type SubscriptionMetadata struct {
	Name string `json:"name"`
}

type LiveSubscription struct {
	ID    string            `json:"id"`
	Links SubscriptionLinks `json:"_links"`
}

type SubscriptionLinks struct {
	Stream SubscriptionLink `json:"stream"`
	Self   SubscriptionLink `json:"self"`
}

type SubscriptionLink struct {
	Href string `json:"href"`
}

// CreateSubscription subscribes to a batch of up to 16 resolved Live queries.
func (client *Client) CreateSubscription(ctx context.Context, resolvedQueries []ResolvedQuery) (*LiveSubscription, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	subscriptionRequest := CreateSubscriptionRequest{
		Queries: make([]SubscriptionQuery, 0, len(resolvedQueries)),
	}

	for _, resolvedQuery := range resolvedQueries {
		alias := resolvedQuery.Alias
		if alias == "" {
			alias = resolvedQuery.Name
		}

		params := resolvedQuery.Params
		if params == nil {
			params = map[string]any{}
		}

		subscriptionRequest.Queries = append(subscriptionRequest.Queries, SubscriptionQuery{
			ID: resolvedQuery.ID,
			Metadata: SubscriptionMetadata{
				Name: alias,
			},
			Params:  params,
			Filters: resolvedQuery.Filters,
		})
	}

	requestBody, err := json.Marshal(subscriptionRequest)
	if err != nil {
		return nil, fmt.Errorf("encode subscription request: %w", err)
	}

	requestURL := fmt.Sprintf("%s/live-subscriptions", client.baseAPIURL)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, bytes.NewReader(requestBody))
	if err != nil {
		return nil, fmt.Errorf("create subscription HTTP request: %w", err)
	}

	request.Header.Set("Content-Type", "application/json")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("send subscription request: %w", err)
	}

	defer response.Body.Close()

	// The Talkdesk docs say 200. We also accept 201, the usual status for "created".
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return nil, &APIError{
			Operation:  "create subscription",
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       readErrorBody(response),
		}
	}

	var subscription LiveSubscription

	decoder := json.NewDecoder(response.Body)

	err = decoder.Decode(&subscription)
	if err != nil {
		return nil, fmt.Errorf("decode subscription response: %w", err)
	}

	return &subscription, nil
}

// DeleteSubscription sends a best-effort DELETE for a subscription when disconnecting
// or shutting down so abandoned subscriptions do not linger on the Talkdesk account.
func (client *Client) DeleteSubscription(ctx context.Context, subscriptionID string) error {
	if subscriptionID == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	requestURL := fmt.Sprintf("%s/live-subscriptions/%s", client.baseAPIURL, url.PathEscape(subscriptionID))

	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, requestURL, nil)
	if err != nil {
		return fmt.Errorf("create delete subscription request: %w", err)
	}

	response, err := client.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("delete subscription: %w", err)
	}
	defer response.Body.Close()

	switch response.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound, http.StatusMethodNotAllowed:
		// 404/405 are treated as non-fatal cleanup outcomes (already expired or unsupported on endpoint).
		return nil
	default:
		return &APIError{
			Operation:  "delete subscription",
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       readErrorBody(response),
		}
	}
}
