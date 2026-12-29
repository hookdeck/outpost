package destwebhook_test

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destwebhook"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		value     string
		wantDelay time.Duration
		wantOK    bool
	}{
		{"delay-seconds", "120", 120 * time.Second, true},
		{"zero seconds", "0", 0, true},
		{"surrounding whitespace", " 30 ", 30 * time.Second, true},
		{"IMF-fixdate in the future", "Tue, 29 Dec 2026 12:05:00 GMT", 5 * time.Minute, true},
		{"RFC 850 date", "Tuesday, 29-Dec-26 12:05:00 GMT", 5 * time.Minute, true},
		{"asctime date", "Tue Dec 29 12:05:00 2026", 5 * time.Minute, true},
		{"date in the past", "Tue, 29 Dec 2026 11:00:00 GMT", 0, true},
		{"date now", "Tue, 29 Dec 2026 12:00:00 GMT", 0, true},
		{"huge delay-seconds", "99999999999999999999999", time.Duration(math.MaxInt64), true},
		{"delay-seconds past time.Duration", "9223372037", time.Duration(math.MaxInt64), true},
		{"date past time.Duration", "Fri, 31 Dec 9999 23:59:59 GMT", time.Duration(math.MaxInt64), true},
		{"empty", "", 0, false},
		{"negative", "-5", 0, false},
		{"plus sign", "+5", 0, false},
		{"fraction", "1.5", 0, false},
		{"unit suffix", "10s", 0, false},
		{"garbage", "soon", 0, false},
		{"date with a numeric zone", "Tue, 29 Dec 2026 12:05:00 +0000", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			delay, ok := destwebhook.ParseRetryAfter(tc.value, now)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantDelay, delay)
		})
	}

	t.Run("date rounds up to a whole second", func(t *testing.T) {
		t.Parallel()
		delay, ok := destwebhook.ParseRetryAfter("Tue, 29 Dec 2026 12:00:10 GMT", now.Add(500*time.Millisecond))
		assert.True(t, ok)
		assert.Equal(t, 10*time.Second, delay)
	})
}

// publishWithResponse publishes one event to a server that answers status
// with the given Retry-After header ("" sends none).
func publishWithResponse(t *testing.T, status int, retryAfter string, opts ...destwebhook.Option) (*destregistry.Delivery, *destregistry.ErrDestinationPublishAttempt) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	delivery, err := publishTo(t, server.URL, opts...)
	require.NotNil(t, delivery)
	require.Equal(t, "failed", delivery.Status)
	var pubErr *destregistry.ErrDestinationPublishAttempt
	require.ErrorAs(t, err, &pubErr)
	return delivery, pubErr
}

func TestWebhookPublisher_RetryAfter(t *testing.T) {
	t.Parallel()

	respect := destwebhook.WithRetryAfter(true, time.Hour)
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		opts       []destwebhook.Option
		want       time.Duration
	}{
		{"429 with delay-seconds", http.StatusTooManyRequests, "120", []destwebhook.Option{respect}, 120 * time.Second},
		{"503 with delay-seconds", http.StatusServiceUnavailable, "60", []destwebhook.Option{respect}, 60 * time.Second},
		{"429 with a date", http.StatusTooManyRequests, time.Now().Add(10 * time.Minute).UTC().Format(http.TimeFormat), []destwebhook.Option{respect}, 10 * time.Minute},
		{"capped at the max", http.StatusTooManyRequests, "86400", []destwebhook.Option{respect}, time.Hour},
		{"500 is ignored", http.StatusInternalServerError, "120", []destwebhook.Option{respect}, 0},
		{"502 is ignored", http.StatusBadGateway, "120", []destwebhook.Option{respect}, 0},
		{"missing header", http.StatusTooManyRequests, "", []destwebhook.Option{respect}, 0},
		{"invalid header", http.StatusTooManyRequests, "soon", []destwebhook.Option{respect}, 0},
		{"negative header", http.StatusTooManyRequests, "-1", []destwebhook.Option{respect}, 0},
		{"date in the past", http.StatusServiceUnavailable, "Mon, 01 Jan 2024 00:00:00 GMT", []destwebhook.Option{respect}, 0},
		{"off by default", http.StatusTooManyRequests, "120", nil, 0},
		{"off", http.StatusTooManyRequests, "120", []destwebhook.Option{destwebhook.WithRetryAfter(false, time.Hour)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			delivery, pubErr := publishWithResponse(t, tc.status, tc.retryAfter, tc.opts...)

			assert.Equal(t, fmt.Sprintf("%d", tc.status), delivery.Code)
			if tc.want == 0 {
				assert.Zero(t, pubErr.RetryAfter)
				// The attempt's response data is exactly what it is without the option.
				assert.Equal(t, map[string]interface{}{"status": tc.status, "body": ""}, delivery.Response)
				return
			}
			// A date is relative to the moment the response is read, so allow a
			// second of drift for it.
			assert.InDelta(t, tc.want.Seconds(), pubErr.RetryAfter.Seconds(), 1)
			assert.Equal(t, int64(pubErr.RetryAfter/time.Second), delivery.Response["retry_after_seconds"])
			// Retry-After changes when to retry, not whether the attempt counts.
			assert.False(t, pubErr.NonRetryable)
			assert.False(t, pubErr.SkipFailureCount)
		})
	}
}
