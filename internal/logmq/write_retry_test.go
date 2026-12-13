package logmq_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hookdeck/outpost/internal/logmq"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outageLogStore fails every write until recover is called, recording when
// each write was tried.
type outageLogStore struct {
	mu        sync.Mutex
	down      bool
	failFirst int // fail this many writes, then succeed (ignored while down)
	calls     []time.Time
	inserted  int
}

var errLogStoreDown = errors.New("log store unavailable")

func (s *outageLogStore) InsertMany(ctx context.Context, entries []*models.LogEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, time.Now())
	if s.down || len(s.calls) <= s.failFirst {
		return errLogStoreDown
	}
	s.inserted += len(entries)
	return nil
}

func (s *outageLogStore) recover() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = false
}

func (s *outageLogStore) snapshot() (calls []time.Duration, inserted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 1; i < len(s.calls); i++ {
		calls = append(calls, s.calls[i].Sub(s.calls[i-1]))
	}
	return calls, s.inserted
}

func (s *outageLogStore) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func newRetryProcessor(t *testing.T, store logmq.LogStore, window time.Duration) *logmq.BatchProcessor {
	t.Helper()
	bp, err := logmq.NewBatchProcessor(context.Background(), testutil.CreateTestLogger(t), store,
		testAlertPipeline(t, &mockAlertEvaluator{}), logmq.BatchProcessorConfig{
			ItemCountThreshold: 1,
			DelayThreshold:     time.Second,
			WriteRetryWindow:   window,
		})
	require.NoError(t, err)
	return bp
}

func newValidMessage() (*mockQueueMessage, *mqs.Message) {
	event := testutil.EventFactory.Any()
	attempt := testutil.AttemptFactory.Any()
	return newMockMessage(models.LogEntry{Event: &event, Attempt: &attempt})
}

// A short outage is ridden out inside the retry window: the message is acked
// and never nacked, so it spends none of its redeliveries.
func TestBatchProcessor_WriteRetry_RecoversWithoutNack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{failFirst: 3}
		bp := newRetryProcessor(t, store, time.Minute)
		defer shutdownBounded(t, bp)

		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))

		time.Sleep(10 * time.Second)
		synctest.Wait()

		assert.True(t, mock.acked.Load(), "recovered write should ack")
		assert.False(t, mock.nacked.Load(), "a write that recovers inside the window must not nack")
		gaps, inserted := store.snapshot()
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}, gaps, "exponential backoff between tries")
		assert.Equal(t, 1, inserted)
	})
}

// An outage longer than the window nacks once, after a final try at the deadline.
func TestBatchProcessor_WriteRetry_GivesUpAfterWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 10*time.Second)
		defer shutdownBounded(t, bp)

		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))

		time.Sleep(time.Minute)
		synctest.Wait()

		assert.True(t, mock.nacked.Load(), "an outage longer than the window nacks")
		assert.False(t, mock.acked.Load())
		// The 8s wait is shortened to reach the 10s boundary.
		gaps, _ := store.snapshot()
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 3 * time.Second}, gaps)
	})
}

// The backoff is capped at 30s.
func TestBatchProcessor_WriteRetry_BackoffCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 3*time.Minute)
		defer shutdownBounded(t, bp)

		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))

		time.Sleep(5 * time.Minute)
		synctest.Wait()

		assert.True(t, mock.nacked.Load())
		gaps, _ := store.snapshot()
		// 1+2+4+8+16 = 31s, then 30s steps while the next try starts by 180s.
		want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30, 30, 29}
		require.Len(t, gaps, len(want))
		for i, w := range want {
			assert.Equal(t, w*time.Second, gaps[i], "gap %d", i)
		}
	})
}

// A zero window keeps the old behaviour: one try, then nack.
func TestBatchProcessor_WriteRetry_ZeroWindowNacksAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 0)
		defer shutdownBounded(t, bp)

		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))
		synctest.Wait()

		assert.True(t, mock.nacked.Load())
		assert.Equal(t, 1, store.callCount())
	})
}

// While a batch retries, the next full batch waits for it instead of failing
// too: the consumer is held back, and both are written once the store is back.
func TestBatchProcessor_WriteRetry_HoldsBackNextBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 5*time.Minute)
		defer shutdownBounded(t, bp)

		first, msg1 := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg1))
		synctest.Wait()

		second, msg2 := newValidMessage()
		added := make(chan struct{})
		go func() {
			defer close(added)
			_ = bp.Add(context.Background(), msg2)
		}()

		time.Sleep(30 * time.Second)
		synctest.Wait()
		select {
		case <-added:
			t.Fatal("Add of the next full batch should wait while the first retries")
		default:
		}
		assert.False(t, first.nacked.Load())
		assert.False(t, second.nacked.Load())

		store.recover()
		time.Sleep(time.Minute)
		synctest.Wait()
		<-added

		assert.True(t, first.acked.Load())
		assert.True(t, second.acked.Load())
		assert.False(t, first.nacked.Load())
		assert.False(t, second.nacked.Load())
		_, inserted := store.snapshot()
		assert.Equal(t, 2, inserted)
	})
}

// Shutdown does not wait out the backoff: the retrying batch is nacked at once.
func TestBatchProcessor_WriteRetry_ShutdownCutsBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 10*time.Minute)

		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))
		time.Sleep(20 * time.Second)
		synctest.Wait()
		require.False(t, mock.nacked.Load(), "still retrying before shutdown")

		start := time.Now()
		shutdownBounded(t, bp)
		assert.Less(t, time.Since(start), time.Second, "shutdown must not wait for the next retry")
		assert.True(t, mock.nacked.Load(), "a batch still failing at shutdown is nacked")
		assert.False(t, mock.acked.Load())
	})
}

// StopRetrying, called when shutdown begins, ends the backoff and unblocks a
// handler waiting in Add behind the retrying batch, so the consumer can stop
// before Shutdown runs.
func TestBatchProcessor_WriteRetry_StopRetryingUnblocksAdd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 10*time.Minute)
		defer shutdownBounded(t, bp)

		first, msg1 := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg1))
		synctest.Wait()

		second, msg2 := newValidMessage()
		added := make(chan struct{})
		go func() {
			defer close(added)
			_ = bp.Add(context.Background(), msg2)
		}()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		select {
		case <-added:
			t.Fatal("Add should wait while the first batch retries")
		default:
		}

		start := time.Now()
		bp.StopRetrying()
		synctest.Wait()
		<-added
		assert.Less(t, time.Since(start), time.Second, "StopRetrying must not wait for the next retry")
		assert.True(t, first.nacked.Load(), "the retrying batch is nacked")
		assert.True(t, second.nacked.Load(), "a later failing batch is nacked on its first try")
		assert.False(t, first.acked.Load())
		assert.False(t, second.acked.Load())
	})
}

func TestBatchProcessor_WriteRetry_RecoversInLastBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &outageLogStore{down: true}
		bp := newRetryProcessor(t, store, 300*time.Second)
		defer shutdownBounded(t, bp)
		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))
		time.Sleep(299 * time.Second)
		synctest.Wait()
		require.False(t, mock.nacked.Load())
		store.recover()
		time.Sleep(time.Second)
		synctest.Wait()
		assert.True(t, mock.acked.Load())
		assert.False(t, mock.nacked.Load())
	})
}

type insertFunc func(context.Context, []*models.LogEntry) error

func (f insertFunc) InsertMany(ctx context.Context, entries []*models.LogEntry) error {
	return f(ctx, entries)
}

func TestBatchProcessor_WriteRetry_SQLState(t *testing.T) {
	for _, code := range []string{"22021", "08006", "40P01"} {
		t.Run(code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				store := insertFunc(func(context.Context, []*models.LogEntry) error {
					calls++
					if calls == 1 {
						return fmt.Errorf("insert attempts failed: %w", &pgconn.PgError{Code: code})
					}
					return nil
				})
				bp := newRetryProcessor(t, store, time.Second)
				defer shutdownBounded(t, bp)
				mock, msg := newValidMessage()
				require.NoError(t, bp.Add(context.Background(), msg))
				synctest.Wait()
				if code == "22021" {
					assert.True(t, mock.nacked.Load(), "invalid encoding must not hold the batcher")
					assert.Equal(t, 1, calls)
					return
				}
				time.Sleep(time.Second)
				synctest.Wait()
				assert.True(t, mock.acked.Load())
				assert.Equal(t, 2, calls)
			})
		})
	}
}

func TestBatchProcessor_WriteRetry_StopDuringInsert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		store := insertFunc(func(ctx context.Context, _ []*models.LogEntry) error {
			calls++
			if calls == 1 {
				return errLogStoreDown
			}
			<-ctx.Done()
			return ctx.Err()
		})
		bp := newRetryProcessor(t, store, time.Minute)
		defer shutdownBounded(t, bp)
		mock, msg := newValidMessage()
		require.NoError(t, bp.Add(context.Background(), msg))
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Equal(t, 2, calls)
		bp.StopRetrying()
		synctest.Wait()
		assert.True(t, mock.nacked.Load(), "shutdown must interrupt an in-progress retry")
		assert.False(t, mock.acked.Load())
	})
}
