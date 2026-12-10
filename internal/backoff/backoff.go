package backoff

import (
	"math"
	"time"
)

type Backoff interface {
	// Duration returns the duration to wait before retrying the operation.
	// Duration accepts the number of times the operation has been retried.
	// If the operation has never been retried, the number should be 0.
	Duration(int) time.Duration
}

type ExponentialBackoff struct {
	Interval time.Duration
	Base     int
}

var _ Backoff = &ExponentialBackoff{}

func (b *ExponentialBackoff) Duration(retries int) time.Duration {
	if retries < 0 {
		retries = 0
	}
	if b.Interval <= 0 || b.Base <= 1 {
		return b.Interval
	}

	// Multiply with saturation: the retry count comes from configuration
	// (retry_max_limit), not from this package, so an unbounded exponent
	// must not wrap the duration negative. A wrapped delay would make the
	// scheduler treat the retry as due immediately, and a MinimumBackoff
	// floor would silently collapse every later delay to the floor.
	result := b.Interval
	base := time.Duration(b.Base)
	for range retries {
		if result > time.Duration(math.MaxInt64)/base {
			return time.Duration(math.MaxInt64)
		}
		result *= base
	}
	return result
}

type ConstantBackoff struct {
	Interval time.Duration
}

var _ Backoff = &ConstantBackoff{}

func (b *ConstantBackoff) Duration(retries int) time.Duration {
	return b.Interval
}

// ScheduledBackoff uses a predefined schedule of delays for each retry attempt.
// If the retry attempt exceeds the schedule length, it returns the last value.
type ScheduledBackoff struct {
	Schedule []time.Duration
}

var _ Backoff = &ScheduledBackoff{}

func (b *ScheduledBackoff) Duration(retries int) time.Duration {
	if len(b.Schedule) == 0 {
		return 0
	}
	if retries < 0 {
		retries = 0
	}
	if retries >= len(b.Schedule) {
		// Return last value for attempts beyond schedule
		return b.Schedule[len(b.Schedule)-1]
	}
	return b.Schedule[retries]
}

// MinimumBackoff raises every delay of Backoff to at least Min.
type MinimumBackoff struct {
	Backoff Backoff
	Min     time.Duration
}

var _ Backoff = &MinimumBackoff{}

func (b *MinimumBackoff) Duration(retries int) time.Duration {
	return max(b.Backoff.Duration(retries), b.Min)
}
