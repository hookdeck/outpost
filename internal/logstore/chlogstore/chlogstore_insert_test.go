package chlogstore

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingConn hands out batches that record how they were driven.
type recordingConn struct {
	chdriver.Conn
	mu      sync.Mutex
	batches []*recordingBatch
	onFlush func()
}

func (c *recordingConn) PrepareBatch(context.Context, string, ...chdriver.PrepareBatchOption) (chdriver.Batch, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := &recordingBatch{conn: c}
	c.batches = append(c.batches, b)
	return b, nil
}

type recordingBatch struct {
	chdriver.Batch
	conn                  *recordingConn
	appends, flushes      int
	sends, aborts, closes int
}

func (b *recordingBatch) Append(...any) error { b.appends++; return nil }
func (b *recordingBatch) Flush() error {
	b.flushes++
	if b.conn.onFlush != nil {
		b.conn.onFlush()
	}
	return nil
}
func (b *recordingBatch) Send() error  { b.sends++; return nil }
func (b *recordingBatch) Abort() error { b.aborts++; return nil }
func (b *recordingBatch) Close() error { b.closes++; return nil }

func largeEntries(n, size int) []*models.LogEntry {
	entries := make([]*models.LogEntry, 0, n)
	for range n {
		event := testutil.EventFactory.Any(testutil.EventFactory.WithData(
			json.RawMessage(`"` + strings.Repeat("x", size) + `"`)))
		attempt := testutil.AttemptFactory.Any(func(a *models.Attempt) { a.EventID = event.ID })
		entries = append(entries, &models.LogEntry{Event: &event, Attempt: &attempt})
	}
	return entries
}

func TestInsertMany_FlushesByBytes(t *testing.T) {
	t.Run("large rows flush per row, small rows do not", func(t *testing.T) {
		conn := &recordingConn{}
		store := NewLogStore(conn, "")
		require.NoError(t, store.InsertMany(context.Background(), largeEntries(5, batchFlushBytes)))

		require.Len(t, conn.batches, 2)
		for _, b := range conn.batches {
			assert.Equal(t, 5, b.appends)
			assert.Equal(t, 5, b.flushes)
			assert.Equal(t, 1, b.sends)
		}

		conn = &recordingConn{}
		store = NewLogStore(conn, "")
		require.NoError(t, store.InsertMany(context.Background(), largeEntries(50, 1000)))
		for _, b := range conn.batches {
			assert.Zero(t, b.flushes)
			assert.Equal(t, 1, b.sends)
		}
	})

	t.Run("flushes track bytes, not rows", func(t *testing.T) {
		conn := &recordingConn{}
		store := NewLogStore(conn, "")
		// 4 rows per MiB -> one flush per 4 rows.
		require.NoError(t, store.InsertMany(context.Background(), largeEntries(8, batchFlushBytes/4)))
		for _, b := range conn.batches {
			assert.Equal(t, 2, b.flushes)
		}
	})
}

func TestInsertMany_CancelledCtxAbortsInsteadOfSend(t *testing.T) {
	t.Run("cancelled before the final send", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		conn := &recordingConn{}
		store := NewLogStore(conn, "")
		cancel()

		err := store.InsertMany(ctx, largeEntries(3, 1000))
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, conn.batches, 1)
		assert.Zero(t, conn.batches[0].sends)
		assert.Equal(t, 1, conn.batches[0].aborts)
	})

	t.Run("cancelled by the last flush, before send", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		conn := &recordingConn{onFlush: cancel}
		store := NewLogStore(conn, "")

		err := store.InsertMany(ctx, largeEntries(1, batchFlushBytes))
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, conn.batches, 1)
		assert.Zero(t, conn.batches[0].sends)
		assert.Equal(t, 1, conn.batches[0].aborts)
	})
}
