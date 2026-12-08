package logmq_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hookdeck/outpost/internal/consumer"
	"github.com/hookdeck/outpost/internal/logmq"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type backlogSubscription struct {
	msgs chan *mqs.Message
}

func (s *backlogSubscription) Receive(ctx context.Context) (*mqs.Message, error) {
	select {
	case msg := <-s.msgs:
		return msg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *backlogSubscription) Shutdown(context.Context) error { return nil }

// A byte budget that fills before a batch has LOG_BATCH_SIZE messages: the
// consumer stops receiving, so a batch is written once it holds half the
// budget instead of waiting for the delay threshold, and the acks free the
// budget for the next messages.
func TestLogMQ_MaxBytesBelowBatchSizeFlushesWhenTheBudgetIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			total   = 10
			held    = 3
			delay   = time.Hour
			batchOf = 100
		)
		ctx, cancel := context.WithCancel(t.Context())
		logger := testutil.CreateTestLogger(t)
		logStore := &mockLogStore{}

		sub := &backlogSubscription{msgs: make(chan *mqs.Message, total)}
		mocks := make([]*mockQueueMessage, total)
		smallest := 1 << 30
		for i := range total {
			event := testutil.EventFactory.Any()
			attempt := testutil.AttemptFactory.Any()
			mock, msg := newMockMessage(models.LogEntry{Event: &event, Attempt: &attempt})
			mocks[i] = mock
			smallest = min(smallest, len(msg.Body))
			sub.msgs <- msg
		}
		acked := func() (n int) {
			for _, mock := range mocks {
				if mock.acked.Load() {
					n++
				}
			}
			return n
		}

		// Three messages always fill the budget, whatever their sizes.
		budget := int64(smallest*(held-1) + 1)
		bp, err := logmq.NewBatchProcessor(ctx, logger, logStore, testAlertPipeline(t, &mockAlertEvaluator{}), logmq.BatchProcessorConfig{
			ItemCountThreshold: batchOf,
			DelayThreshold:     delay,
			MaxBytes:           budget,
		})
		require.NoError(t, err)
		defer shutdownBounded(t, bp)

		done := make(chan error, 1)
		go func() {
			done <- consumer.New(sub, logmq.NewMessageHandler(logger, bp),
				consumer.WithConcurrency(1),
				consumer.WithMaxBytes(budget),
			).Run(ctx)
		}()

		// No time passes: batches are written without the timer. The last
		// messages may stay under half the budget and wait for the delay
		// threshold.
		synctest.Wait()
		assert.GreaterOrEqual(t, acked(), total-held+1, "batches waited for the delay threshold")
		for _, n := range logStore.batchSizes() {
			assert.LessOrEqual(t, n, held, "a batch held more than the budget allows")
		}

		time.Sleep(delay)
		synctest.Wait()
		assert.Equal(t, total, acked())
		events, _ := logStore.getInserted()
		assert.Len(t, events, total)

		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}
