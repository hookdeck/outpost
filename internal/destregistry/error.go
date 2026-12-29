package destregistry

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type ErrDestinationValidation struct {
	Errors []ValidationErrorDetail `json:"errors"`
}

type ValidationErrorDetail struct {
	Field string `json:"field"`
	Type  string `json:"type"`
}

func (e *ErrDestinationValidation) Error() string {
	return fmt.Sprintf("validation failed")
}

func NewErrDestinationValidation(errors []ValidationErrorDetail) error {
	return &ErrDestinationValidation{Errors: errors}
}

// ErrDestinationRateLimited: a limit on Outpost's side stopped validation.
type ErrDestinationRateLimited struct {
	Code       string
	RetryAfter time.Duration
}

func (e *ErrDestinationRateLimited) Error() string {
	return "rate limited: " + e.Code
}

// ErrDestinationUnavailable: validation could not run on Outpost's side.
type ErrDestinationUnavailable struct {
	Code string
}

func (e *ErrDestinationUnavailable) Error() string {
	return "unavailable: " + e.Code
}

type ErrDestinationPublishAttempt struct {
	Err      error
	Provider string
	Data     map[string]interface{}
	// NonRetryable: no automatic retry is scheduled for this failure.
	NonRetryable bool
	// SkipFailureCount: the failure is left out of the consecutive-failure count.
	SkipFailureCount bool
	// RetryAfter: the destination asked to wait at least this long before the
	// next attempt. The automatic retry waits the longer of this and the retry
	// schedule's delay. Zero: no request.
	RetryAfter time.Duration
}

var _ error = &ErrDestinationPublishAttempt{}

func (e *ErrDestinationPublishAttempt) Error() string {
	return fmt.Sprintf("failed to publish to %s: %v", e.Provider, e.Err)
}

func NewErrDestinationPublishAttempt(err error, provider string, data map[string]interface{}) error {
	return &ErrDestinationPublishAttempt{Err: err, Provider: provider, Data: data}
}

// NewFormatError returns the (*Delivery, error) a publisher should return when
// formatting an event fails before it can be sent (e.g. an invalid key/partition
// template or an unparseable payload). It records a failed attempt so the failure
// is visible to the customer and the message is acked, instead of nacking into the DLQ.
//
// message is the customer-facing string persisted on the attempt (ResponseData);
// when empty a generic default is used. The raw err is carried only in the returned
// error (for logs/telemetry) and is not persisted on the attempt.
func NewFormatError(provider, message string, err error) (*Delivery, error) {
	if message == "" {
		message = "could not format event for delivery"
	}
	return &Delivery{
			Status:   "failed",
			Code:     "ERR",
			Response: map[string]interface{}{"error": message},
		}, NewErrDestinationPublishAttempt(err, provider, map[string]interface{}{
			"error": "format_failed",
		})
}

// NewErrPublishCanceled creates an error for when publish is canceled (e.g., service shutdown).
// This should return nil Delivery to trigger nack → requeue for another instance.
// See: https://github.com/hookdeck/outpost/issues/571
func NewErrPublishCanceled(provider string) error {
	return &ErrDestinationPublishAttempt{
		Err:      context.Canceled,
		Provider: provider,
		Data:     map[string]interface{}{"error": "canceled"},
	}
}

var ErrPublisherClosed = errors.New("publisher is closed")
