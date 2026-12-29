package deliverymq_test

import (
	"errors"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/backoff"
	"github.com/hookdeck/outpost/internal/deliverymq"
	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func retryAfterErr(retryAfter time.Duration) error {
	return &destregistry.ErrDestinationPublishAttempt{
		Err:        errors.New("request failed with status 429"),
		Provider:   "webhook",
		Data:       map[string]interface{}{"status": 429},
		RetryAfter: retryAfter,
	}
}

// TestMessageHandler_RetryAfter checks the next retry waits
// max(schedule delay, RetryAfter). The webhook provider sets RetryAfter only
// when DESTINATIONS_WEBHOOK_RESPECT_RETRY_AFTER is on, already capped, so a
// zero RetryAfter is the flag-off case.
func TestMessageHandler_RetryAfter(t *testing.T) {
	t.Parallel()

	// Schedule: 10s for the first retry, 60s for the second.
	schedule := deliverymq.WithRetryPolicyResolver(fakeResolver{"webhook": {
		&backoff.ScheduledBackoff{Schedule: []time.Duration{10 * time.Second, 60 * time.Second}}, 10,
	}})
	for _, tc := range []struct {
		name       string
		attempt    int
		retryAfter time.Duration
		want       time.Duration
	}{
		{"no Retry-After keeps the schedule", 1, 0, 10 * time.Second},
		{"longer Retry-After delays the retry", 1, 5 * time.Minute, 5 * time.Minute},
		{"shorter Retry-After doesn't speed it up", 2, 30 * time.Second, 60 * time.Second},
		{"equal Retry-After", 2, 60 * time.Second, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runFailedDelivery(t, "webhook", tc.attempt, false, retryAfterErr(tc.retryAfter), schedule)

			assert.True(t, run.msg.acked)
			require.Len(t, run.scheduler.entries, 1)
			for _, e := range run.scheduler.entries {
				assert.Equal(t, tc.want, e.delay)
			}
			// The attempt counts as it does without Retry-After.
			require.Len(t, run.logs.entries, 1)
			assert.Equal(t, 11, run.logs.entries[0].AttemptMax)
			assert.False(t, run.logs.entries[0].NonRetryable)
			assert.False(t, run.logs.entries[0].SkipFailureCount)
		})
	}

	t.Run("no retry past the retry limit", func(t *testing.T) {
		t.Parallel()
		run := runFailedDelivery(t, "webhook", 11, false, retryAfterErr(time.Minute), schedule)
		assert.Empty(t, run.scheduler.schedules)
	})

	t.Run("manual retry", func(t *testing.T) {
		t.Parallel()
		run := runFailedDelivery(t, "webhook", 2, true, retryAfterErr(5*time.Minute), schedule)
		require.Len(t, run.scheduler.entries, 1)
		for _, e := range run.scheduler.entries {
			assert.Equal(t, 5*time.Minute, e.delay)
		}
	})
}
