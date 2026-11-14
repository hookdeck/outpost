package models

import (
	"encoding/json"
	"strconv"

	"github.com/hookdeck/outpost/internal/idgen"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/rediskey"
)

type EventTelemetry struct {
	TraceID      string
	SpanID       string
	ReceivedTime string // format time.RFC3339Nano
}

type DeliveryTelemetry struct {
	TraceID string
	SpanID  string
}

var _ mqs.IncomingMessage = &Event{}

func (e *Event) FromMessage(msg *mqs.Message) error {
	return json.Unmarshal(msg.Body, e)
}

// dataRef decodes a JSON value into *Data by keeping the sub-slice of the input
// that json.Unmarshal passes, instead of copying it like json.RawMessage does.
// The capacity is capped so an append can't write into the surrounding message.
type dataRef struct{ dst *Data }

func (r dataRef) UnmarshalJSON(b []byte) error {
	*r.dst = b[:len(b):len(b)]
	return nil
}

// eventDecoder decodes an Event with Data kept as a sub-slice of the input:
// its shallower Data field shadows Event.Data.
type eventDecoder struct {
	*Event
	Data dataRef `json:"data"`
}

// eventRef decodes into a *Event like json does (null clears it, a missing
// field leaves it alone) with Data kept as a sub-slice of the input.
type eventRef struct{ dst **Event }

func (r eventRef) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		*r.dst = nil
		return nil
	}
	if *r.dst == nil {
		*r.dst = &Event{}
	}
	e := *r.dst
	return json.Unmarshal(b, &eventDecoder{Event: e, Data: dataRef{&e.Data}})
}

func (e *Event) ToMessage() (*mqs.Message, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &mqs.Message{Body: data}, nil
}

// DeliveryTask represents a task to deliver an event to a destination.
// This is a message type used by: publishmq -> deliverymq, retry -> deliverymq
type DeliveryTask struct {
	// MessageID identifies the event's delivery to the destination across
	// retries, automatic and manual.
	MessageID     string             `json:"message_id,omitempty"`
	Event         Event              `json:"event"`
	DestinationID string             `json:"destination_id"`
	Attempt       int                `json:"attempt"`
	Manual        bool               `json:"manual"`
	Telemetry     *DeliveryTelemetry `json:"telemetry,omitempty"`
}

var _ mqs.IncomingMessage = &DeliveryTask{}

// FromMessage decodes the task. Event.Data aliases msg.Body.
func (t *DeliveryTask) FromMessage(msg *mqs.Message) error {
	return json.Unmarshal(msg.Body, &struct {
		*DeliveryTask
		Event eventDecoder `json:"event"`
	}{t, eventDecoder{&t.Event, dataRef{&t.Event.Data}}})
}

func (t *DeliveryTask) ToMessage() (*mqs.Message, error) {
	data, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return &mqs.Message{Body: data}, nil
}

// IdempotencyKey returns the key used for idempotency checks.
// Uses tenant_id:event_id:destination_id:attempt_number so that:
//   - Manual and auto retries with the same attempt_number are deduplicated (race protection)
//   - Each new attempt gets a fresh key (no need to clear on failure)
//   - MQ redeliveries of the same message are still deduplicated
//   - Tenants never share a key: event and destination IDs can repeat across tenants
func (t *DeliveryTask) IdempotencyKey() string {
	return rediskey.IDs(t.Event.TenantID, t.Event.ID, t.DestinationID) + ":" + strconv.Itoa(t.Attempt)
}

// RetryID returns the ID used for scheduling and canceling retries.
// Uses tenant_id:event_id:destination_id so a manual retry replaces or cancels the pending automatic retry
// for the same tenant, event and destination.
func RetryID(tenantID, eventID, destinationID string) string {
	return rediskey.IDs(tenantID, eventID, destinationID)
}

// NewDeliveryTask creates a new DeliveryTask for an event and destination.
func NewDeliveryTask(event Event, destinationID string) DeliveryTask {
	return DeliveryTask{
		MessageID:     idgen.Message(),
		Event:         event,
		DestinationID: destinationID,
		Attempt:       1,
	}
}

// NewManualDeliveryTask creates a new DeliveryTask for a manual retry.
// attemptNumber is the 1-indexed attempt number derived from the count of prior attempts.
// messageID is the MessageID of the attempt being retried, so that the retry
// continues the same message; when it is empty (an attempt logged before
// attempts kept it) the retry gets a new one.
func NewManualDeliveryTask(event Event, destinationID string, attemptNumber int, messageID string) DeliveryTask {
	if messageID == "" {
		messageID = idgen.Message()
	}
	return DeliveryTask{
		MessageID:     messageID,
		Event:         event,
		DestinationID: destinationID,
		Attempt:       attemptNumber,
		Manual:        true,
	}
}

// LogEntry represents a message for the log queue.
//
// IMPORTANT: Both Event and Attempt are REQUIRED. The logstore requires both
// to exist for proper data consistency. The logmq consumer validates this
// requirement and rejects entries missing either field.
type LogEntry struct {
	Event       *Event       `json:"event"`
	Attempt     *Attempt     `json:"attempt"`
	Destination *Destination `json:"destination,omitempty"` // carried for alert evaluation in logmq; ignored by logstore

	// Inputs to alert evaluation; not stored. AttemptMax is the attempt count
	// the delivery was allowed (retries + 1); 0 = unknown.
	AttemptMax       int  `json:"attempt_max,omitempty"`
	NonRetryable     bool `json:"non_retryable,omitempty"`
	SkipFailureCount bool `json:"skip_failure_count,omitempty"`
}

var _ mqs.IncomingMessage = &LogEntry{}

// FromMessage decodes the entry. Event.Data aliases msg.Body.
func (e *LogEntry) FromMessage(msg *mqs.Message) error {
	return json.Unmarshal(msg.Body, &struct {
		*LogEntry
		Event eventRef `json:"event"`
	}{e, eventRef{&e.Event}})
}

func (e *LogEntry) ToMessage() (*mqs.Message, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &mqs.Message{Body: data}, nil
}
