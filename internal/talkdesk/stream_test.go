package talkdesk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// recordingHandler keeps what RunStream sends to it. It stops the test once targetEvents arrive.
type recordingHandler struct {
	mu                sync.Mutex
	events            []*StreamEvent
	streamErrors      []*StreamEvent
	connectionChanges []bool
	reconnects        int
	targetEvents      int
	stop              context.CancelFunc
}

func (handler *recordingHandler) HandleEvent(streamEvent *StreamEvent) {
	handler.mu.Lock()
	handler.events = append(handler.events, streamEvent)
	shouldStop := handler.targetEvents <= 1 || len(handler.events) >= handler.targetEvents
	handler.mu.Unlock()
	if shouldStop {
		handler.stop()
	}
}

func (handler *recordingHandler) HandleConnectionChange(subscriptionIndex int, connected bool) {
	handler.mu.Lock()
	handler.connectionChanges = append(handler.connectionChanges, connected)
	handler.mu.Unlock()
}

func (handler *recordingHandler) HandleReconnect(subscriptionIndex int) {
	handler.mu.Lock()
	handler.reconnects++
	handler.mu.Unlock()
}

func (handler *recordingHandler) HandleStreamError(subscriptionIndex int, streamEvent *StreamEvent) {
	handler.mu.Lock()
	handler.streamErrors = append(handler.streamErrors, streamEvent)
	handler.mu.Unlock()
}

// TestRunStream runs the full flow against a fake Talkdesk server:
// create a subscription, connect to the stream, receive ping/error/result events, and delete on exit.
func TestRunStream(t *testing.T) {
	var deletedMu sync.Mutex
	deleted := false

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	mux.HandleFunc("/live-subscriptions", func(writer http.ResponseWriter, request *http.Request) {
		fmt.Fprintf(
			writer,
			`{"id":"sub-001","_links":{"stream":{"href":"%s/live-subscriptions/sub-001/stream?token=abc"}}}`,
			server.URL,
		)
	})

	mux.HandleFunc("/live-subscriptions/sub-001", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			deletedMu.Lock()
			deleted = true
			deletedMu.Unlock()
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(writer, request)
	})

	mux.HandleFunc("/live-subscriptions/sub-001/stream", func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Query().Get("token") != "abc" {
			t.Errorf("expected the stream token in the URL")
		}

		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(writer, "event:ping\ndata:ping\n\n")
		fmt.Fprint(writer, "event:error\ndata:{\"message\":\"temporary\"}\n\n")
		fmt.Fprint(writer, "event:result\n")
		fmt.Fprint(writer, `data:{"metadata":{"name":"total_arrived_contacts","timestamp":"2020-11-13T18:17:43Z"},"result":[{"_value":3}]}`+"\n\n")
		writer.(http.Flusher).Flush()

		<-request.Context().Done()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	handler := &recordingHandler{stop: cancel}

	err := newTestClient(server).RunStreams(
		ctx,
		[]ResolvedQuery{{ID: "query-001", Name: "total_arrived_contacts", Alias: "total_arrived_contacts"}},
		handler,
	)
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if len(handler.events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(handler.events))
	}

	if len(handler.streamErrors) != 1 {
		t.Errorf("expected 1 stream error event, got %d", len(handler.streamErrors))
	}

	if len(handler.connectionChanges) != 2 || !handler.connectionChanges[0] || handler.connectionChanges[1] {
		t.Errorf("expected connection changes [true false], got %v", handler.connectionChanges)
	}

	deletedMu.Lock()
	wasDeleted := deleted
	deletedMu.Unlock()
	if !wasDeleted {
		t.Error("expected subscription cleanup DELETE to be sent on shutdown")
	}
}

// TestRunStreamsMultipleSubscriptions exercises the parallel >16-query path under -race.
func TestRunStreamsMultipleSubscriptions(t *testing.T) {
	var created atomic.Int32
	var deleted atomic.Int32

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	mux.HandleFunc("/live-subscriptions", func(writer http.ResponseWriter, request *http.Request) {
		var req CreateSubscriptionRequest
		if err := json.NewDecoder(request.Body).Decode(&req); err != nil {
			t.Errorf("decode create sub: %v", err)
		}
		id := fmt.Sprintf("sub-%d", created.Add(1))
		fmt.Fprintf(
			writer,
			`{"id":%q,"_links":{"stream":{"href":"%s/stream/%s?query=%s"}}}`,
			id,
			server.URL,
			id,
			req.Queries[0].Metadata.Name,
		)
	})

	mux.HandleFunc("/live-subscriptions/", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodDelete {
			deleted.Add(1)
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(writer, request)
	})

	mux.HandleFunc("/stream/", func(writer http.ResponseWriter, request *http.Request) {
		qName := request.URL.Query().Get("query")
		writer.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(writer, "event:result\ndata:{\"metadata\":{\"name\":%q,\"timestamp\":\"2026-12-05T10:00:00Z\"},\"result\":[{\"_value\":1}]}\n\n", qName)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	})

	queries := make([]ResolvedQuery, 17)
	for i := range queries {
		queries[i] = ResolvedQuery{
			ID:    fmt.Sprintf("id-%d", i),
			Name:  fmt.Sprintf("q_%d", i),
			Alias: fmt.Sprintf("q_%d", i),
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	handler := &recordingHandler{targetEvents: 2, stop: cancel}
	err := newTestClient(server).RunStreams(ctx, queries, handler)
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if got := created.Load(); got != 2 {
		t.Errorf("expected 2 subscriptions created for 17 queries, got %d", got)
	}
	if got := deleted.Load(); got != 2 {
		t.Errorf("expected 2 subscriptions deleted on shutdown, got %d", got)
	}
}

func TestIsPermanentErrorAndListQueriesWithRetry(t *testing.T) {
	if !IsPermanentError(&APIError{StatusCode: http.StatusUnauthorized}) {
		t.Error("401 APIError must be permanent")
	}
	if IsPermanentError(&APIError{StatusCode: http.StatusTooManyRequests}) {
		t.Error("429 APIError must be retryable")
	}
	if IsPermanentError(&APIError{StatusCode: http.StatusInternalServerError}) {
		t.Error("500 APIError must be retryable")
	}
	if !IsPermanentError(&oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusUnauthorized}}) {
		t.Error("401 oauth2.RetrieveError must be permanent")
	}

	// Transient 503 followed by 200 succeeds on retry.
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"total":1,"count":1,"_embedded":{"queries":[{"id":"q1","name":"total_arrived_contacts"}]}}`)
	}))
	defer server.Close()

	res, err := newTestClient(server).listQueriesWithRetry(context.Background(), 5*time.Millisecond, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	if res.Count != 1 || attempts.Load() != 2 {
		t.Errorf("expected 2 attempts and 1 query, got attempts=%d count=%d", attempts.Load(), res.Count)
	}

	// Permanent 403 fails immediately without retrying.
	var permAttempts atomic.Int32
	permServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		permAttempts.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer permServer.Close()

	if _, err := newTestClient(permServer).listQueriesWithRetry(context.Background(), 5*time.Millisecond, 20*time.Millisecond); err == nil {
		t.Fatal("expected error on 403")
	}
	if permAttempts.Load() != 1 {
		t.Errorf("expected permanent 403 to fail on first attempt, got %d attempts", permAttempts.Load())
	}
}

// TestConnectStreamErrorHidesToken checks that the secret stream token is not in the error text.
func TestConnectStreamErrorHidesToken(t *testing.T) {
	client := &Client{httpClient: &http.Client{}}

	subscription := &LiveSubscription{}
	subscription.Links.Stream.Href = "http://127.0.0.1:1/live-subscriptions/sub-001/stream?token=secret-token"

	_, err := client.ConnectStream(context.Background(), subscription)
	if err == nil {
		t.Fatal("expected a connection error")
	}

	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("the error contains the stream token: %v", err)
	}
}
