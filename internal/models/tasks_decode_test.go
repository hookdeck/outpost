package models_test

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var decodePayloads = map[string]string{
	"object":      `{"z":1,"a":[1,2,{"b":null}],"s":"xé\"y"}`,
	"whitespace":  "{ \"a\" :\n 1 , \"b\" : [ ] }",
	"html":        `{"a":"<b>&</b>"}`,
	"big number":  `{"n":12345678901234567890.123456789e5}`,
	"null":        `null`,
	"string":      `"hello"`,
	"empty":       `{}`,
	"nested deep": `{"a":{"b":{"c":{"d":[{"e":"f"}]}}}}`,
}

func eventJSON(data string) string {
	return `{"id":"evt_1","tenant_id":"t1","destination_id":"d1","matched_destination_ids":["d1","d2"],` +
		`"topic":"a.b","eligible_for_retry":true,"time":"2026-01-02T03:04:05Z","metadata":{"k":"v"},` +
		`"data":` + data + `,"telemetry":{"TraceID":"tr","SpanID":"sp","ReceivedTime":"x"}}`
}

func TestFromMessage_MatchesPlainUnmarshal(t *testing.T) {
	t.Parallel()

	for name, data := range decodePayloads {
		t.Run(name, func(t *testing.T) {
			ev := eventJSON(data)
			taskBody := `{"message_id":"m1","event":` + ev + `,"destination_id":"d1","attempt":3,"manual":true,"telemetry":{"TraceID":"a","SpanID":"b"}}`
			logBody := `{"event":` + ev + `,"attempt":{"id":"att_1","attempt_number":2,"response_data":{"body":"ok"}},` +
				`"destination":{"id":"d1","tenant_id":"t1","type":"webhook","topics":["*"]},"attempt_max":4,"non_retryable":true}`

			var wantEvent, gotEvent models.Event
			require.NoError(t, json.Unmarshal([]byte(ev), &wantEvent))
			require.NoError(t, gotEvent.FromMessage(&mqs.Message{Body: []byte(ev)}))
			assert.Equal(t, wantEvent, gotEvent)

			var wantTask, gotTask models.DeliveryTask
			require.NoError(t, json.Unmarshal([]byte(taskBody), &wantTask))
			require.NoError(t, gotTask.FromMessage(&mqs.Message{Body: []byte(taskBody)}))
			assert.Equal(t, wantTask, gotTask)

			var wantEntry, gotEntry models.LogEntry
			require.NoError(t, json.Unmarshal([]byte(logBody), &wantEntry))
			require.NoError(t, gotEntry.FromMessage(&mqs.Message{Body: []byte(logBody)}))
			assert.Equal(t, wantEntry, gotEntry)
		})
	}
}

func TestFromMessage_MissingAndNullFields(t *testing.T) {
	t.Parallel()

	bodies := []string{
		`{}`,
		`{"event":null,"attempt":null}`,
		`{"event":{"id":"e"},"destination_id":"d"}`,
		`{"event":{"id":"e","data":null}}`,
		`{"event":{}}`,
		`{"event":{"data":{}}}`,
		`{"event":{"data":{"a":1}}}`,
	}
	for _, body := range bodies {
		var wantTask, gotTask models.DeliveryTask
		require.NoError(t, json.Unmarshal([]byte(body), &wantTask))
		require.NoError(t, gotTask.FromMessage(&mqs.Message{Body: []byte(body)}))
		assert.Equal(t, wantTask, gotTask, body)

		var wantEntry, gotEntry models.LogEntry
		require.NoError(t, json.Unmarshal([]byte(body), &wantEntry))
		require.NoError(t, gotEntry.FromMessage(&mqs.Message{Body: []byte(body)}))
		assert.Equal(t, wantEntry, gotEntry, body)
	}
}

func TestFromMessage_PrePopulatedTargets(t *testing.T) {
	t.Parallel()

	bodies := []string{
		`{}`,
		`{"event":null}`,
		`{"event":{"topic":"new"}}`,
		`{"event":{"data":{"new":1}}}`,
		`{"event":{"id":"e2","data":null},"attempt":null}`,
	}
	prior := func() models.Event {
		return models.Event{ID: "old", Topic: "old", Data: models.Data(`{"old":true}`), Metadata: models.Metadata{"k": "v"}}
	}
	for _, body := range bodies {
		wantTask := models.DeliveryTask{DestinationID: "old", Event: prior()}
		gotTask := models.DeliveryTask{DestinationID: "old", Event: prior()}
		require.NoError(t, json.Unmarshal([]byte(body), &wantTask))
		require.NoError(t, gotTask.FromMessage(&mqs.Message{Body: []byte(body)}))
		assert.Equal(t, wantTask, gotTask, body)

		wantEvent, gotEvent := prior(), prior()
		wantEntry := models.LogEntry{Event: &wantEvent, Attempt: &models.Attempt{ID: "old"}}
		gotEntry := models.LogEntry{Event: &gotEvent, Attempt: &models.Attempt{ID: "old"}}
		require.NoError(t, json.Unmarshal([]byte(body), &wantEntry))
		require.NoError(t, gotEntry.FromMessage(&mqs.Message{Body: []byte(body)}))
		assert.Equal(t, wantEntry, gotEntry, body)
	}
}

func TestFromMessage_InvalidJSONErrors(t *testing.T) {
	t.Parallel()

	bodies := []string{
		``, `{`, `{"event":{"data":}}`, `[]`, `{"attempt":"x"}`,
		`{"event":"x"}`, `{"event":[]}`, `{"event":{"id":1}}`, `{"event":{"id":1,"data":{"a":1}}}`,
		`{"event":{"data":{"a":1},"topic":5}}`, `{"event":{"time":"nope"}}`,
	}
	for _, body := range bodies {
		msg := &mqs.Message{Body: []byte(body)}
		var wantTask, task models.DeliveryTask
		wantErr := json.Unmarshal([]byte(body), &wantTask)
		require.Error(t, wantErr, body)
		gotErr := task.FromMessage(msg)
		require.Error(t, gotErr, body)
		// Messages for type mismatches name the decoder's wrapper types.
		assert.IsType(t, wantErr, gotErr, body)
		assert.Equal(t, wantTask, task, body)
		var wantEntry, entry models.LogEntry
		wantErr = json.Unmarshal([]byte(body), &wantEntry)
		require.Error(t, wantErr, body)
		gotErr = entry.FromMessage(msg)
		require.Error(t, gotErr, body)
		assert.IsType(t, wantErr, gotErr, body)
		assert.Equal(t, wantEntry, entry, body)
	}
}

func inBody(body, data []byte) bool {
	if len(data) == 0 {
		return false
	}
	b, d := uintptr(unsafe.Pointer(&body[0])), uintptr(unsafe.Pointer(&data[0]))
	return d >= b && d+uintptr(len(data)) <= b+uintptr(len(body))
}

func TestFromMessage_DataAliasesBody(t *testing.T) {
	t.Parallel()

	event := testutil.EventFactory.Any(testutil.EventFactory.WithData(json.RawMessage(`{"a": 1}`)))
	msg, err := (&models.LogEntry{Event: &event, Attempt: &models.Attempt{ID: "a"}}).ToMessage()
	require.NoError(t, err)
	task := models.NewDeliveryTask(event, "d1")
	taskMsg, err := task.ToMessage()
	require.NoError(t, err)

	var entry models.LogEntry
	require.NoError(t, entry.FromMessage(msg))
	assert.True(t, inBody(msg.Body, entry.Event.Data))
	assert.Equal(t, len(entry.Event.Data), cap(entry.Event.Data), "capacity must not extend into the rest of the body")

	var decoded models.DeliveryTask
	require.NoError(t, decoded.FromMessage(taskMsg))
	assert.True(t, inBody(taskMsg.Body, decoded.Event.Data))
	assert.Equal(t, len(decoded.Event.Data), cap(decoded.Event.Data))

	// The decoded value stays correct when the message is the only owner of
	// the bytes and everything else around it is garbage collected.
	want := string(decoded.Event.Data)
	taskMsg.QueueMessage = nil
	taskMsg = nil
	runtime.GC()
	assert.Equal(t, want, string(decoded.Event.Data))

	// Appending to the aliased data must not corrupt the body that follows it.
	bodyCopy := string(msg.Body)
	_ = append(entry.Event.Data, "XXXX"...)
	assert.Equal(t, bodyCopy, string(msg.Body))
}

const guardPayloadSize = 1 << 20

func guardMessages(t *testing.T) (task, entry *mqs.Message) {
	t.Helper()
	payload := `{"blob":"` + strings.Repeat("x", guardPayloadSize-64) + `"}`
	event := testutil.EventFactory.Any(testutil.EventFactory.WithData(json.RawMessage(payload)))
	deliveryTask := models.NewDeliveryTask(event, "d1")
	task, err := deliveryTask.ToMessage()
	require.NoError(t, err)
	entry, err = (&models.LogEntry{Event: &event, Attempt: &models.Attempt{ID: "a"}}).ToMessage()
	require.NoError(t, err)
	return task, entry
}

// The guard tests are not parallel: allocation counts would include other
// tests' garbage.
func TestDeliveryTaskFromMessage_DoesNotCopyData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	msg, _ := guardMessages(t)
	var decodeErr error
	got := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var task models.DeliveryTask
			if err := task.FromMessage(msg); err != nil {
				decodeErr = err
			}
		}
	}).AllocedBytesPerOp()
	require.NoError(t, decodeErr)
	t.Logf("%d bytes/op for a %d byte message", got, len(msg.Body))
	assert.Less(t, got, int64(guardPayloadSize/8), "FromMessage copies the event data")
}

func TestLogEntryFromMessage_DoesNotCopyData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	_, msg := guardMessages(t)
	var decodeErr error
	got := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var entry models.LogEntry
			if err := entry.FromMessage(msg); err != nil {
				decodeErr = err
			}
		}
	}).AllocedBytesPerOp()
	require.NoError(t, decodeErr)
	t.Logf("%d bytes/op for a %d byte message", got, len(msg.Body))
	assert.Less(t, got, int64(guardPayloadSize/8), "FromMessage copies the event data")
}
