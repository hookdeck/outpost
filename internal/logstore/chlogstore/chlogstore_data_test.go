package chlogstore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/hookdeck/outpost/internal/logstore/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const guardPayloadSize = 1 << 20

var errNotFound = errors.New("not found")

func guardEntry(tenantID string) *models.LogEntry {
	payload := json.RawMessage(`{"blob":"` + strings.Repeat("x", guardPayloadSize-64) + `"}`)
	event := testutil.EventFactory.AnyPointer(
		testutil.EventFactory.WithTenantID(tenantID),
		testutil.EventFactory.WithData(payload),
	)
	attempt := testutil.AttemptFactory.AnyPointer(
		testutil.AttemptFactory.WithTenantID(tenantID),
		testutil.AttemptFactory.WithEventID(event.ID),
		testutil.AttemptFactory.WithDestinationID(event.DestinationID),
		testutil.AttemptFactory.WithAttemptNumber(1),
	)
	return &models.LogEntry{Event: event, Attempt: attempt}
}

// discardConn hands out batches that drop what is appended, so allocations
// measured around InsertMany are the store's own, not the driver's.
type discardConn struct{ chdriver.Conn }

func (discardConn) PrepareBatch(context.Context, string, ...chdriver.PrepareBatchOption) (chdriver.Batch, error) {
	return discardBatch{}, nil
}

type discardBatch struct{ chdriver.Batch }

func (discardBatch) Append(...any) error { return nil }
func (discardBatch) Send() error         { return nil }
func (discardBatch) Close() error        { return nil }
func (discardBatch) Abort() error        { return nil }
func (discardBatch) Flush() error        { return nil }

// The guard tests are not parallel: allocation counts would include other
// tests' garbage.
func TestInsertMany_DoesNotCopyData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	store := NewLogStore(discardConn{}, "")
	entries := []*models.LogEntry{guardEntry("t1")}
	ctx := context.Background()
	var insertErr error
	got := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := store.InsertMany(ctx, entries); err != nil {
				insertErr = err
			}
		}
	}).AllocedBytesPerOp()
	require.NoError(t, insertErr)
	t.Logf("%d bytes/op for an event and an attempt row with %d bytes of data", got, guardPayloadSize)
	assert.Less(t, got, int64(guardPayloadSize/8), "InsertMany copies the event data")
}

// A read allocates the block the driver reads (1x the data) and the row the
// driver copies out of it (1x). Any copy in the store adds another 1x.
func TestRead_DoesNotCopyData(t *testing.T) {
	testutil.CheckIntegrationTest(t)
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}

	chDB := setupClickHouseConnection(t)
	ctx := context.Background()
	store := NewLogStore(chDB, "")
	entry := guardEntry("read_guard_tenant")
	require.NoError(t, store.InsertMany(ctx, []*models.LogEntry{entry}))

	tenants := []string{entry.Event.TenantID}
	reads := map[string]func() (models.Data, error){
		"ListEvent": func() (models.Data, error) {
			res, err := store.ListEvent(ctx, driver.ListEventRequest{TenantIDs: tenants, Limit: 1})
			if err != nil {
				return nil, err
			}
			if len(res.Data) != 1 {
				return nil, errNotFound
			}
			return res.Data[0].Data, nil
		},
		"ListAttempt": func() (models.Data, error) {
			res, err := store.ListAttempt(ctx, driver.ListAttemptRequest{TenantIDs: tenants, Limit: 1, Include: driver.AllFields})
			if err != nil {
				return nil, err
			}
			if len(res.Data) != 1 {
				return nil, errNotFound
			}
			return res.Data[0].Event.Data, nil
		},
		"RetrieveEvent": func() (models.Data, error) {
			event, err := store.RetrieveEvent(ctx, driver.RetrieveEventRequest{EventID: entry.Event.ID})
			if err != nil {
				return nil, err
			}
			if event == nil {
				return nil, errNotFound
			}
			return event.Data, nil
		},
		"RetrieveAttempt": func() (models.Data, error) {
			rec, err := store.RetrieveAttempt(ctx, driver.RetrieveAttemptRequest{AttemptID: entry.Attempt.ID})
			if err != nil {
				return nil, err
			}
			if rec == nil {
				return nil, errNotFound
			}
			return rec.Event.Data, nil
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			data, err := read()
			require.NoError(t, err)
			require.Equal(t, string(entry.Event.Data), string(data))

			var readErr error
			got := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := read(); err != nil {
						readErr = err
					}
				}
			}).AllocedBytesPerOp()
			require.NoError(t, readErr)
			t.Logf("%d bytes/op for %d bytes of data", got, guardPayloadSize)
			assert.Less(t, got, int64(guardPayloadSize*5/2), "%s copies the event data", name)
		})
	}
}

func TestListAttempt_WithoutDataReadsEmptyData(t *testing.T) {
	testutil.CheckIntegrationTest(t)

	chDB := setupClickHouseConnection(t)
	ctx := context.Background()
	store := NewLogStore(chDB, "")
	event := testutil.EventFactory.AnyPointer(testutil.EventFactory.WithTenantID("empty_data_tenant"))
	attempt := testutil.AttemptFactory.AnyPointer(
		testutil.AttemptFactory.WithTenantID(event.TenantID),
		testutil.AttemptFactory.WithEventID(event.ID),
		testutil.AttemptFactory.WithDestinationID(event.DestinationID),
	)
	require.NoError(t, store.InsertMany(ctx, []*models.LogEntry{{Event: event, Attempt: attempt}}))

	res, err := store.ListAttempt(ctx, driver.ListAttemptRequest{TenantIDs: []string{event.TenantID}})
	require.NoError(t, err)
	require.Len(t, res.Data, 1)
	assert.Equal(t, json.RawMessage{}, res.Data[0].Event.Data)
}
