package opevents_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/opevents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttemptFailedEvent_Payload(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	disabledAt := ts.Add(time.Hour)
	dest := &models.Destination{
		ID:               "des_1",
		TenantID:         "tnt_1",
		Type:             "webhook",
		Topics:           models.Topics{"user.created"},
		Config:           models.Config{"url": "https://example.com/hook"},
		Credentials:      models.Credentials{"secret": "cred-value"},
		DeliveryMetadata: models.DeliveryMetadata{"source": "meta-value"},
		CreatedAt:        ts,
		UpdatedAt:        ts,
		DisabledAt:       &disabledAt,
	}
	event := &models.Event{
		ID:       "evt_1",
		TenantID: "tnt_1",
		Topic:    "user.created",
		Time:     ts,
		Data:     models.Data(`{"k":"v"}`),
	}
	attempt := &models.Attempt{
		ID:            "att_1",
		TenantID:      "tnt_1",
		EventID:       "evt_1",
		DestinationID: "des_1",
		AttemptNumber: 1,
		Status:        models.AttemptStatusFailed,
		Time:          ts,
		Code:          "500",
	}

	got, err := json.Marshal(opevents.AttemptFailedEvent(opevents.NewAlertDestination(dest), event, attempt).Data)
	require.NoError(t, err)

	const want = `{"tenant_id":"tnt_1","event":{"id":"evt_1","tenant_id":"tnt_1","destination_id":"","matched_destination_ids":null,"topic":"user.created","eligible_for_retry":false,"time":"2026-01-02T03:04:05Z","metadata":null,"data":{"k":"v"}},"attempt":{"id":"att_1","tenant_id":"tnt_1","event_id":"evt_1","destination_id":"des_1","destination_type":"","attempt_number":1,"manual":false,"status":"failed","time":"2026-01-02T03:04:05Z","code":"500","response_data":null,"latency_ms":null},"destination":{"id":"des_1","tenant_id":"tnt_1","type":"webhook","topics":["user.created"],"config":{"url":"https://example.com/hook"},"created_at":"2026-01-02T03:04:05Z","disabled_at":"2026-01-02T04:04:05Z"}}`
	assert.JSONEq(t, want, string(got))
}
