package models_test

import (
	"encoding/json"
	"testing"

	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEvent_ToMessage_FromMessage_PreservesKeyOrder verifies that serialising
// an Event to an MQ message and deserialising it back preserves the original
// JSON key order in Event.Data.
func TestEvent_ToMessage_FromMessage_PreservesKeyOrder(t *testing.T) {
	t.Parallel()

	rawData := json.RawMessage(`{"z":1,"a":2}`)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithData(rawData),
	)

	msg, err := event.ToMessage()
	require.NoError(t, err)

	var restored models.Event
	err = restored.FromMessage(msg)
	require.NoError(t, err)

	assert.Equal(t, string(rawData), string(restored.Data))
}

// TestDeliveryTask_ToMessage_FromMessage_PreservesKeyOrder verifies that
// the nested Event.Data inside a DeliveryTask survives an MQ round-trip
// with its original key order intact.
func TestDeliveryTask_ToMessage_FromMessage_PreservesKeyOrder(t *testing.T) {
	t.Parallel()

	rawData := json.RawMessage(`{"z":1,"a":2}`)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithData(rawData),
	)
	task := models.NewDeliveryTask(event, "dest_123")

	msg, err := task.ToMessage()
	require.NoError(t, err)

	var restored models.DeliveryTask
	err = restored.FromMessage(msg)
	require.NoError(t, err)

	assert.Equal(t, string(rawData), string(restored.Event.Data))
}

// TestLogEntry_ToMessage_FromMessage_PreservesKeyOrder verifies that
// the nested Event.Data inside a LogEntry survives an MQ round-trip
// with its original key order intact.
func TestLogEntry_ToMessage_FromMessage_PreservesKeyOrder(t *testing.T) {
	t.Parallel()

	rawData := json.RawMessage(`{"z":1,"a":2}`)
	event := testutil.EventFactory.AnyPointer(
		testutil.EventFactory.WithData(rawData),
	)
	attempt := testutil.AttemptFactory.AnyPointer(
		testutil.AttemptFactory.WithEventID(event.ID),
	)
	entry := &models.LogEntry{
		Event:   event,
		Attempt: attempt,
	}

	msg, err := entry.ToMessage()
	require.NoError(t, err)

	var restored models.LogEntry
	err = restored.FromMessage(msg)
	require.NoError(t, err)

	assert.Equal(t, string(rawData), string(restored.Event.Data))
}

// TestLogEntry_DestinationWireCompat covers a rolling upgrade: an old producer
// sends the full destination, an old consumer decodes the new slim one.
func TestLogEntry_DestinationWireCompat(t *testing.T) {
	t.Parallel()

	t.Run("new consumer reads old message", func(t *testing.T) {
		t.Parallel()
		old := `{"event":{"id":"evt_1"},"attempt":{"id":"att_1"},"destination":{"id":"des_1","tenant_id":"tnt_1","type":"webhook","topics":["*"],"config":{"url":"https://example.com"},"credentials":{"secret":"s"},"delivery_metadata":{"k":"v"},"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","disabled_at":null}}`

		var entry models.LogEntry
		require.NoError(t, json.Unmarshal([]byte(old), &entry))

		require.NotNil(t, entry.Destination)
		assert.Equal(t, "des_1", entry.Destination.ID)
		assert.Equal(t, "tnt_1", entry.Destination.TenantID)
		assert.Equal(t, "webhook", entry.Destination.Type)
		assert.Equal(t, models.Topics{"*"}, entry.Destination.Topics)
		assert.Equal(t, models.Config{"url": "https://example.com"}, entry.Destination.Config)
	})

	t.Run("old consumer reads new message", func(t *testing.T) {
		t.Parallel()
		dest := testutil.DestinationFactory.Any()
		body, err := json.Marshal(models.LogEntry{
			Event:       testutil.EventFactory.AnyPointer(),
			Attempt:     testutil.AttemptFactory.AnyPointer(),
			Destination: dest.Info(),
		})
		require.NoError(t, err)

		var old struct {
			Destination *models.Destination `json:"destination"`
		}
		require.NoError(t, json.Unmarshal(body, &old))

		require.NotNil(t, old.Destination)
		assert.Equal(t, dest.ID, old.Destination.ID)
		assert.Equal(t, dest.TenantID, old.Destination.TenantID)
		assert.Equal(t, dest.Type, old.Destination.Type)
		assert.Equal(t, dest.Topics, old.Destination.Topics)
		assert.Equal(t, dest.Config, old.Destination.Config)
	})
}

func TestDeliveryTask_MessageID_NewPerDeliveryAndManualRetry(t *testing.T) {
	t.Parallel()

	event := testutil.EventFactory.Any()
	first := models.NewDeliveryTask(event, "dest_1")
	again := models.NewDeliveryTask(event, "dest_1")
	manual := models.NewManualDeliveryTask(event, "dest_1", 2)

	require.NotEmpty(t, first.MessageID)
	assert.NotEqual(t, first.MessageID, again.MessageID)
	assert.NotEqual(t, first.MessageID, manual.MessageID, "a manual retry gets a new message ID")
	assert.NotContains(t, first.MessageID, event.ID, "not derived from the event ID")
}

func TestDeliveryKeys_IDsWithColons(t *testing.T) {
	t.Parallel()

	a := models.DeliveryTask{Event: models.Event{TenantID: "tnt", ID: "evt:1"}, DestinationID: "dest", Attempt: 1}
	b := models.DeliveryTask{Event: models.Event{TenantID: "tnt", ID: "evt"}, DestinationID: "1:dest", Attempt: 1}

	assert.NotEqual(t, a.IdempotencyKey(), b.IdempotencyKey())
	assert.NotEqual(t, models.RetryID("tnt", "evt:1", "dest"), models.RetryID("tnt", "evt", "1:dest"))

	plain := models.DeliveryTask{Event: models.Event{TenantID: "tnt_1", ID: "evt_1"}, DestinationID: "des_1", Attempt: 2}
	assert.Equal(t, "tnt_1:evt_1:des_1:2", plain.IdempotencyKey(), "IDs without special characters keep their key")
	assert.Equal(t, "tnt_1:evt_1:des_1", models.RetryID("tnt_1", "evt_1", "des_1"))
}

func TestDeliveryKeys_ScopedByTenant(t *testing.T) {
	t.Parallel()

	task := func(tenantID string) models.DeliveryTask {
		return models.DeliveryTask{Event: models.Event{TenantID: tenantID, ID: "evt"}, DestinationID: "des", Attempt: 1}
	}
	t1, t2 := task("t1"), task("t2")
	assert.NotEqual(t, t1.IdempotencyKey(), t2.IdempotencyKey())
	assert.NotEqual(t, models.RetryID("t1", "evt", "des"), models.RetryID("t2", "evt", "des"))

	assert.NotEqual(t, models.RetryID("t:1", "evt", "d"), models.RetryID("t", "1:evt", "d"))
	x := models.DeliveryTask{Event: models.Event{TenantID: "t:1", ID: "evt"}, DestinationID: "d", Attempt: 1}
	y := models.DeliveryTask{Event: models.Event{TenantID: "t", ID: "1:evt"}, DestinationID: "d", Attempt: 1}
	assert.NotEqual(t, x.IdempotencyKey(), y.IdempotencyKey())
}
