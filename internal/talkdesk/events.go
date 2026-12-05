package talkdesk

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrInvalidEventData means one event had bad JSON data. The stream itself is still good,
	// so the caller can skip the event and read the next one.
	ErrInvalidEventData = errors.New("invalid SSE event data")

	// ErrNoValue means a result had 0 rows or a null/empty _value (as opposed to multiple rows).
	ErrNoValue = errors.New("result has no scalar value")

	// ErrMultiRow means a result had more than 1 row (for example a list or grouped query).
	ErrMultiRow = errors.New("result has multiple rows")
)

type StreamEvent struct {
	Type    string
	Data    StreamEventData
	RawData string
}

// StreamEventData is the JSON in the "data:" line of a result event. For example:
//
//	{"metadata":{"name":"total_arrived_contacts","timestamp":"2020-11-13T18:17:43.091587Z"},"result":[{"_value":0}]}
type StreamEventData struct {
	Metadata StreamEventMetaData `json:"metadata"`
	Result   json.RawMessage     `json:"result"`
}

type StreamEventMetaData struct {
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
}

// resultRow is one row of the "result" list. We keep "_value" raw, because it can be
// a number (0) or a number in a string ("0.5").
type resultRow struct {
	Value json.RawMessage `json:"_value"`
}

type StreamReader struct {
	reader *bufio.Reader
}

// NewStreamReader wraps an SSE response body for event-by-event reading.
func NewStreamReader(stream io.Reader) *StreamReader {
	return &StreamReader{reader: bufio.NewReader(stream)}
}

// Next reads lines until a blank line ends an event, then returns that event.
// An SSE event looks like this:
//
//	event:result
//	data:{"metadata":{...},"result":[...]}
//	<blank line>
//
// Heartbeat/keepalive events (event:ping, event:heartbeat) and server errors (event:error)
// are returned with RawData populated instead of failing JSON decoding as a result event.
func (streamReader *StreamReader) Next() (*StreamEvent, error) {
	var eventType string
	var dataLines []string
	sawEventField := false

	for {
		line, err := streamReader.reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("read SSE stream: %w", err)
		}

		line = strings.TrimRight(line, "\r\n")

		// SSE comment lines (for example ": keepalive") are ignored per spec,
		// without discarding data already accumulated for an in-progress event.
		if strings.HasPrefix(line, ":") {
			if err == io.EOF {
				if len(dataLines) == 0 && !(sawEventField && isHeartbeatEvent(eventType)) {
					return nil, io.EOF
				}
				break
			}
			continue
		}

		if strings.HasPrefix(line, "event:") {
			eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			sawEventField = true
		}

		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}

		// A blank line ends the event.
		if line == "" {
			if len(dataLines) > 0 || (sawEventField && isHeartbeatEvent(eventType)) {
				break
			}

			eventType = ""
			sawEventField = false
		}

		if err == io.EOF {
			if len(dataLines) == 0 && !(sawEventField && isHeartbeatEvent(eventType)) {
				return nil, io.EOF
			}
			break
		}
	}

	rawData := strings.Join(dataLines, "\n")

	if isHeartbeatEvent(eventType) {
		return &StreamEvent{
			Type:    eventType,
			RawData: rawData,
		}, nil
	}

	if eventType == "error" {
		return &StreamEvent{
			Type:    eventType,
			RawData: rawData,
		}, nil
	}

	// Default SSE event type is "result" / "message" / empty: decode result payload.
	var eventData StreamEventData

	err := json.Unmarshal([]byte(rawData), &eventData)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidEventData, err)
	}

	return &StreamEvent{
		Type:    eventType,
		Data:    eventData,
		RawData: rawData,
	}, nil
}

func isHeartbeatEvent(eventType string) bool {
	return eventType == "ping" || eventType == "heartbeat"
}

// RowCount returns the number of rows in the result. For a list query, for example
// a list of live contacts, this is the number of items in the list.
func (eventData StreamEventData) RowCount() (int, error) {
	var rows []json.RawMessage

	err := json.Unmarshal(eventData.Result, &rows)
	if err != nil {
		return 0, fmt.Errorf("result is not a list of rows: %w", err)
	}

	return len(rows), nil
}

// Value returns the number in the result. It works only for a result with
// one row and one numeric "_value", for example [{"_value":12}].
func (eventData StreamEventData) Value() (float64, error) {
	var rows []resultRow

	err := json.Unmarshal(eventData.Result, &rows)
	if err != nil {
		return 0, fmt.Errorf("result is not a list of rows: %w", err)
	}

	if len(rows) == 0 {
		return 0, ErrNoValue
	}

	if len(rows) > 1 {
		return 0, fmt.Errorf("%w: got %d", ErrMultiRow, len(rows))
	}

	rawValue := strings.TrimSpace(string(rows[0].Value))
	if rawValue == "" || rawValue == "null" || rawValue == `""` {
		return 0, ErrNoValue
	}

	value, err := parseNumericValue(rows[0].Value)
	if err != nil {
		return 0, fmt.Errorf("result row has no numeric _value: %q", rawValue)
	}

	return value, nil
}

// GroupedValues extracts a map of group label -> numeric _value from a grouped query result,
// for example [{"ring_group":"sales","_value":4},{"ring_group":"support","_value":2}].
// If result has rows but zero valid group entries can be extracted (for example wrong group_label),
// it returns an error so the misconfiguration is surfaced in event error metrics.
func (eventData StreamEventData) GroupedValues(groupKey string) (map[string]float64, error) {
	var rows []map[string]json.RawMessage

	if err := json.Unmarshal(eventData.Result, &rows); err != nil {
		return nil, fmt.Errorf("result is not a list of objects: %w", err)
	}

	values := make(map[string]float64, len(rows))

	for _, row := range rows {
		rawGroup, hasGroup := row[groupKey]
		rawVal, hasVal := row["_value"]
		if !hasGroup || !hasVal {
			continue
		}

		groupName := parseGroupLabel(rawGroup)
		if groupName == "" {
			continue
		}

		val, err := parseNumericValue(rawVal)
		if err != nil {
			continue
		}

		values[groupName] = val
	}

	if len(rows) > 0 && len(values) == 0 {
		return nil, fmt.Errorf("no valid rows matched group_label %q across %d rows", groupKey, len(rows))
	}

	return values, nil
}

func parseNumericValue(raw json.RawMessage) (float64, error) {
	text := strings.TrimSpace(string(raw))
	text = strings.Trim(text, `"`)
	return strconv.ParseFloat(text, 64)
}

func parseGroupLabel(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}

	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return ""
	}
	return text
}

// Time returns the time when Talkdesk calculated the result.
func (metadata StreamEventMetaData) Time() (time.Time, error) {
	return time.Parse(time.RFC3339Nano, metadata.Timestamp)
}
