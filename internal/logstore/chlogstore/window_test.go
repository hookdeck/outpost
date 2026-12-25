package chlogstore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/logstore/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type windowCall struct {
	window string
	args   []any
}

func TestRetrieveByWindow_CoversAllTimesWithoutOverlap(t *testing.T) {
	t.Parallel()

	before := time.Now()
	var calls []windowCall
	row, err := retrieveByWindow("event_time", func(window string, args []any) (*models.Event, error) {
		calls = append(calls, windowCall{window, args})
		return nil, nil
	})
	after := time.Now()
	require.NoError(t, err)
	assert.Nil(t, row)

	last := len(lookupWindowAges)
	require.Len(t, calls, last+1)
	for i, age := range lookupWindowAges {
		start := calls[i].args[0].(time.Time)
		assert.WithinRange(t, start, before.Add(-age), after.Add(-age))
		if i == 0 {
			assert.Equal(t, "event_time >= ?", calls[i].window, "the newest window has no upper bound")
			continue
		}
		assert.Equal(t, "event_time >= ? AND event_time < ?", calls[i].window)
		assert.Equal(t, calls[i-1].args[0], calls[i].args[1], "a window ends where the newer one starts")
	}
	assert.Equal(t, "event_time < ?", calls[last].window, "the oldest window has no lower bound")
	assert.Equal(t, calls[last-1].args[0], calls[last].args[0])
}

func TestRetrieveByWindow_StopsAtFirstRowOrError(t *testing.T) {
	t.Parallel()

	found := &models.Event{ID: "evt"}
	errQuery := errors.New("query failed")
	for _, tc := range []struct {
		name string
		row  *models.Event
		err  error
	}{
		{name: "row", row: found},
		{name: "error", err: errQuery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			row, err := retrieveByWindow("event_time", func(string, []any) (*models.Event, error) {
				calls++
				if calls < 2 {
					return nil, nil
				}
				return tc.row, tc.err
			})
			assert.Equal(t, 2, calls)
			assert.Equal(t, tc.row, row)
			assert.Equal(t, tc.err, err)
		})
	}
}

func TestRetrieve_FindsRowsOfAnyAge(t *testing.T) {
	testutil.CheckIntegrationTest(t)
	t.Parallel()

	chDB := setupClickHouseConnection(t)
	ctx := context.Background()
	store := NewLogStore(chDB, "")

	const day = 24 * time.Hour
	tenantID, destID := "age_tenant", "age_dest"
	now := time.Now().Truncate(time.Millisecond)
	ages := []time.Duration{-2 * day, 0, day - time.Minute, day, day + time.Minute, 7 * day, 30 * day, 400 * day}

	var entries []*models.LogEntry
	for i, age := range ages {
		event := testutil.EventFactory.AnyPointer(
			testutil.EventFactory.WithID(fmt.Sprintf("age_evt_%d", i)),
			testutil.EventFactory.WithTenantID(tenantID),
			testutil.EventFactory.WithDestinationID(destID),
			testutil.EventFactory.WithTime(now.Add(-age)),
		)
		entries = append(entries, &models.LogEntry{
			Event: event,
			Attempt: testutil.AttemptFactory.AnyPointer(
				testutil.AttemptFactory.WithID(fmt.Sprintf("age_att_%d", i)),
				testutil.AttemptFactory.WithTenantID(tenantID),
				testutil.AttemptFactory.WithEventID(event.ID),
				testutil.AttemptFactory.WithDestinationID(destID),
				testutil.AttemptFactory.WithAttemptNumber(1),
				testutil.AttemptFactory.WithTime(now.Add(-age)),
			),
		})
	}
	require.NoError(t, store.InsertMany(ctx, entries))

	for i, age := range ages {
		t.Run(age.String(), func(t *testing.T) {
			event, err := store.RetrieveEvent(ctx, driver.RetrieveEventRequest{TenantID: tenantID, EventID: entries[i].Event.ID})
			require.NoError(t, err)
			require.NotNil(t, event)
			assert.Equal(t, entries[i].Event.ID, event.ID)
			assert.True(t, event.Time.Equal(now.Add(-age)))

			record, err := store.RetrieveAttempt(ctx, driver.RetrieveAttemptRequest{TenantID: tenantID, AttemptID: entries[i].Attempt.ID})
			require.NoError(t, err)
			require.NotNil(t, record)
			assert.Equal(t, entries[i].Attempt.ID, record.Attempt.ID)
			assert.True(t, record.Attempt.Time.Equal(now.Add(-age)))
		})
	}
}
