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
	// automatic retries; a manual retry gets a new one.
	MessageID     string             `json:"message_id,omitempty"`
	Event         Event              `json:"event"`
	DestinationID string             `json:"destination_id"`
	Attempt       int                `json:"attempt"`
	Manual        bool               `json:"manual"`
	Telemetry     *DeliveryTelemetry `json:"telemetry,omitempty"`
}

var _ mqs.IncomingMessage = &DeliveryTask{}

func (t *DeliveryTask) FromMessage(msg *mqs.Message) error {
	return json.Unmarshal(msg.Body, t)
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
func NewManualDeliveryTask(event Event, destinationID string, attemptNumber int) DeliveryTask {
	return DeliveryTask{
		MessageID:     idgen.Message(),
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
	Event       *Event           `json:"event"`
	Attempt     *Attempt         `json:"attempt"`
	Destination *DestinationInfo `json:"destination,omitempty"` // carried for alert evaluation in logmq; ignored by logstore

	// Inputs to alert evaluation; not stored. AttemptMax is the attempt count
	// the delivery was allowed (retries + 1); 0 = unknown.
	AttemptMax       int  `json:"attempt_max,omitempty"`
	NonRetryable     bool `json:"non_retryable,omitempty"`
	SkipFailureCount bool `json:"skip_failure_count,omitempty"`
}

var _ mqs.IncomingMessage = &LogEntry{}

func (e *LogEntry) FromMessage(msg *mqs.Message) error {
	return json.Unmarshal(msg.Body, e)
}

func (e *LogEntry) ToMessage() (*mqs.Message, error) {
	data, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &mqs.Message{Body: data}, nil
}
