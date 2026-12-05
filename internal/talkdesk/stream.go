package talkdesk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	initialRetryDelay = time.Second
	maxRetryDelay     = 30 * time.Second

	// Talkdesk sends each query at least once every 60 seconds, also when the value
	// does not change. If we get nothing for longer than this, the connection is dead.
	streamIdleTimeout = 2 * time.Minute

	// cleanupTimeout bounds the best-effort DELETE /live-subscriptions/{id} call on disconnect/shutdown.
	cleanupTimeout = 3 * time.Second

	// maxLoggedErrorBytes truncates server-side SSE error frames before logging.
	maxLoggedErrorBytes = 1024
)

// StreamHandler receives what happens on the stream. The metrics package implements it.
type StreamHandler interface {
	HandleEvent(streamEvent *StreamEvent)
	HandleConnectionChange(subscriptionIndex int, connected bool)
	HandleReconnect(subscriptionIndex int)
	HandleStreamError(subscriptionIndex int, streamEvent *StreamEvent)
}

func (client *Client) ConnectStream(ctx context.Context, subscription *LiveSubscription) (io.ReadCloser, error) {
	// The stream URL contains a token for this subscription, so we use it exactly as Talkdesk gives it.
	streamURL := subscription.Links.Stream.Href

	if streamURL == "" {
		return nil, fmt.Errorf("subscription does not contain a stream url")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)

	if err != nil {
		return nil, fmt.Errorf("create stream request: %w", err)
	}

	request.Header.Set("Accept", "text/event-stream")

	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("connect to subscription stream: %w", removeURLFromError(err))
	}

	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()

		return nil, &APIError{
			Operation:  "subscription stream",
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       readErrorBody(response),
		}
	}

	return response.Body, nil
}

// RunStreams splits liveQueries into batches of at most MaxQueriesPerSubscription (16)
// and runs one SSE stream goroutine per batch until ctx is cancelled.
func (client *Client) RunStreams(
	ctx context.Context,
	liveQueries []ResolvedQuery,
	handler StreamHandler,
) error {
	batches := ChunkQueries(liveQueries, MaxQueriesPerSubscription)
	if len(batches) == 0 {
		return fmt.Errorf("no live queries to stream")
	}
	if len(batches) == 1 {
		return client.RunStream(ctx, 0, batches[0], handler)
	}

	var wg sync.WaitGroup
	for idx, batch := range batches {
		wg.Add(1)
		go func(subIdx int, queries []ResolvedQuery) {
			defer wg.Done()
			_ = client.RunStream(ctx, subIdx, queries, handler)
		}(idx, batch)
	}

	wg.Wait()
	return ctx.Err()
}

// RunStream keeps one subscription stream connected to Talkdesk Live until ctx is cancelled.
// When the stream stops, it waits with exponential backoff + jitter (1s..30s) before reconnecting.
func (client *Client) RunStream(
	ctx context.Context,
	subscriptionIndex int,
	liveQueries []ResolvedQuery,
	handler StreamHandler,
) error {
	retryDelay := initialRetryDelay
	attempt := 0

	for {
		if attempt > 0 {
			handler.HandleReconnect(subscriptionIndex)
		}
		attempt++

		receivedEvents, err := client.streamOnce(ctx, subscriptionIndex, liveQueries, handler)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		// The connection worked for a time, so start again from the shortest wait.
		if receivedEvents {
			retryDelay = initialRetryDelay
		}

		wait := jitterDelay(retryDelay)

		log.Printf(
			"Talkdesk Live stream %d stopped, reconnecting in %s: %v",
			subscriptionIndex,
			wait.Round(time.Millisecond),
			err,
		)

		err = waitForRetry(ctx, wait)
		if err != nil {
			return err
		}

		retryDelay = min(retryDelay*2, maxRetryDelay)
	}
}

// streamOnce creates a new subscription, connects to its stream and reads events
// until the stream stops. It returns true if at least one result event arrived.
//
// We create a new subscription for each connection. The stream URL contains a token
// that can expire, and a new subscription always gives us a new token.
func (client *Client) streamOnce(
	ctx context.Context,
	subscriptionIndex int,
	liveQueries []ResolvedQuery,
	handler StreamHandler,
) (bool, error) {
	receivedEvents := false

	subscription, err := client.CreateSubscription(ctx, liveQueries)
	if err != nil {
		return receivedEvents, err
	}

	log.Printf(
		"Created Talkdesk Live subscription %d: id=%s queries=%d",
		subscriptionIndex,
		subscription.ID,
		len(liveQueries),
	)

	defer func(subID string) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if delErr := client.DeleteSubscription(cleanupCtx, subID); delErr != nil {
			log.Printf("Cleanup Talkdesk Live subscription %s: %v", subID, delErr)
		}
	}(subscription.ID)

	// If no event arrives before the idle timer fires, the timer cancels streamCtx.
	// This closes the connection and makes streamReader.Next() return an error.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	idleTimer := time.AfterFunc(streamIdleTimeout, cancelStream)
	defer idleTimer.Stop()

	stream, err := client.ConnectStream(streamCtx, subscription)
	if err != nil {
		return receivedEvents, err
	}

	defer stream.Close()

	handler.HandleConnectionChange(subscriptionIndex, true)
	defer handler.HandleConnectionChange(subscriptionIndex, false)

	streamReader := NewStreamReader(stream)

	for {
		streamEvent, err := streamReader.Next()

		if errors.Is(err, ErrInvalidEventData) {
			log.Printf("Skipped Talkdesk Live event on stream %d: %v", subscriptionIndex, err)

			continue
		}

		if err != nil {
			if streamCtx.Err() != nil && ctx.Err() == nil {
				return receivedEvents, fmt.Errorf("no events received for %s", streamIdleTimeout)
			}

			return receivedEvents, err
		}

		idleTimer.Reset(streamIdleTimeout)

		switch streamEvent.Type {
		case "ping", "heartbeat":
			continue
		case "error":
			log.Printf("Talkdesk Live stream %d error event: %s", subscriptionIndex, truncateForLog(streamEvent.RawData, maxLoggedErrorBytes))
			handler.HandleStreamError(subscriptionIndex, streamEvent)
			continue
		default:
			receivedEvents = true
			handler.HandleEvent(streamEvent)
		}
	}
}

// jitterDelay applies +/-20% jitter so multiple subscriptions do not retry in lockstep.
func jitterDelay(base time.Duration) time.Duration {
	if base <= 0 {
		return base
	}
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(base) * factor)
}

func truncateForLog(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "...(truncated)"
}

// removeURLFromError removes the request URL from an HTTP client error.
// Go puts the full URL in the error text, and the stream URL contains a secret token.
// Errors go into the logs, so the token must not be in them.
func removeURLFromError(err error) error {
	var urlError *url.Error

	if errors.As(err, &urlError) {
		return fmt.Errorf("%s <stream URL removed>: %w", urlError.Op, urlError.Err)
	}

	return err
}

func waitForRetry(ctx context.Context, retryDelay time.Duration) error {
	timer := time.NewTimer(retryDelay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()

	case <-timer.C:
		return nil
	}
}
