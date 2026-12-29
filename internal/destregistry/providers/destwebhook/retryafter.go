package destwebhook

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
)

// maxRetryAfterSeconds is the largest delay-seconds value that fits a
// time.Duration.
const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

// ParseRetryAfter parses a Retry-After header value (RFC 9110 section 10.2.3):
// delay-seconds or an HTTP-date, in any of the three date formats a recipient
// must accept. It returns the delay from now, rounded up to a whole second.
//
// ok is false for a missing or invalid value, including a negative or
// fractional number. A date that has passed is valid and gives 0. A delay too
// long for a time.Duration gives the longest one.
func ParseRetryAfter(value string, now time.Time) (delay time.Duration, ok bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if isDigits(value) {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds > maxRetryAfterSeconds {
			// Only a value too large for int64 fails to parse here.
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(seconds) * time.Second, true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delay = date.Sub(now)
	switch {
	case delay <= 0:
		return 0, true
	case delay > time.Duration(math.MaxInt64)-time.Second:
		return time.Duration(math.MaxInt64), true
	}
	return (delay + time.Second - 1).Truncate(time.Second), true
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// retryAfter returns how long a 429 or 503 response asks to wait before the
// next attempt, capped at maxDelay. It returns 0 for other statuses and for a
// missing or invalid header. A Retry-After on a 3xx is about following the
// redirect, not about retrying, so it's ignored.
func retryAfter(resp *http.Response, maxDelay time.Duration, now time.Time) time.Duration {
	if resp == nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return 0
	}
	delay, ok := ParseRetryAfter(resp.Header.Get("Retry-After"), now)
	if !ok {
		return 0
	}
	return max(min(delay, maxDelay), 0)
}

// applyRetryAfter sets the Retry-After delay of a failed attempt on its
// publish error, for the retry scheduler, and on its response data as
// retry_after_seconds, so the attempt shows why its retry came later.
func applyRetryAfter(result *HTTPRequestResult, maxDelay time.Duration, now time.Time) {
	delay := retryAfter(result.Response, maxDelay, now)
	if delay <= 0 || result.Delivery == nil || result.Delivery.Response == nil {
		return
	}
	var pubErr *destregistry.ErrDestinationPublishAttempt
	if !errors.As(result.Error, &pubErr) {
		return
	}
	pubErr.RetryAfter = delay
	result.Delivery.Response["retry_after_seconds"] = int64(delay / time.Second)
}
