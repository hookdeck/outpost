package deliverymq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hookdeck/outpost/internal/backoff"
	"github.com/hookdeck/outpost/internal/consumer"
	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/idempotence"
	"github.com/hookdeck/outpost/internal/logging"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/scheduler"
	"github.com/hookdeck/outpost/internal/tenantstore"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

func idempotencyKeyFromDeliveryTask(task models.DeliveryTask) string {
	return "idempotency:deliverymq:" + task.IdempotencyKey()
}

var (
	errDestinationDisabled = errors.New("destination disabled")
	errDestinationExpired  = errors.New("destination expired")
	errDestinationTypeOff  = errors.New("destination type excluded")
)

// Error types to distinguish between different stages of delivery
type PreDeliveryError struct {
	err error
}

func (e *PreDeliveryError) Error() string {
	return fmt.Sprintf("pre-delivery error: %v", e.err)
}

func (e *PreDeliveryError) Unwrap() error {
	return e.err
}

type AttemptError struct {
	err error
}

func (e *AttemptError) Error() string {
	return fmt.Sprintf("attempt error: %v", e.err)
}

func (e *AttemptError) Unwrap() error {
	return e.err
}

type PostDeliveryError struct {
	err error
}

func (e *PostDeliveryError) Error() string {
	return fmt.Sprintf("post-delivery error: %v", e.err)
}

func (e *PostDeliveryError) Unwrap() error {
	return e.err
}

type messageHandler struct {
	eventTracer    DeliveryTracer
	logger         *logging.Logger
	logMQ          LogPublisher
	tenantStore    DestinationGetter
	retryScheduler RetryScheduler
	retryBackoff   backoff.Backoff
	retryMaxLimit  int
	idempotence    idempotence.Idempotence
	publisher      Publisher
	retryResolver  RetryPolicyResolver
	excludedTypes  map[string]struct{}
}

// RetryPolicyResolver gives a destination type its own retry policy; ok=false
// means the type uses the handler's global policy.
type RetryPolicyResolver interface {
	RetryPolicy(destinationType string) (b backoff.Backoff, maxRetries int, ok bool)
}

// MessageHandlerOption configures optional behavior of the delivery handler.
type MessageHandlerOption func(*messageHandler)

// WithRetryPolicyResolver lets destination types override the global retry policy.
func WithRetryPolicyResolver(r RetryPolicyResolver) MessageHandlerOption {
	return func(h *messageHandler) { h.retryResolver = r }
}

// WithExcludedDestinationTypes drops deliveries to destinations of the given
// types, without an attempt.
func WithExcludedDestinationTypes(types ...string) MessageHandlerOption {
	return func(h *messageHandler) {
		h.excludedTypes = make(map[string]struct{}, len(types))
		for _, t := range types {
			h.excludedTypes[t] = struct{}{}
		}
	}
}

func (h *messageHandler) retryPolicy(destinationType string) (backoff.Backoff, int) {
	if h.retryResolver != nil {
		if b, maxRetries, ok := h.retryResolver.RetryPolicy(destinationType); ok {
			return b, max(maxRetries, 0)
		}
	}
	return h.retryBackoff, h.retryMaxLimit
}

type Publisher interface {
	PublishEvent(ctx context.Context, destination *models.Destination, event *models.Event) (*models.Attempt, error)
}

type LogPublisher interface {
	Publish(ctx context.Context, entry models.LogEntry) error
}

type RetryScheduler interface {
	Schedule(ctx context.Context, task string, delay time.Duration, opts ...scheduler.ScheduleOption) error
	Cancel(ctx context.Context, taskID string) error
}

type DestinationGetter interface {
	RetrieveDestination(ctx context.Context, tenantID, destID string) (*models.Destination, error)
}

type DeliveryTracer interface {
	Deliver(ctx context.Context, task *models.DeliveryTask, destination *models.Destination) (context.Context, trace.Span)
}

func NewMessageHandler(
	logger *logging.Logger,
	logMQ LogPublisher,
	tenantStore DestinationGetter,
	publisher Publisher,
	eventTracer DeliveryTracer,
	retryScheduler RetryScheduler,
	retryBackoff backoff.Backoff,
	retryMaxLimit int,
	idempotence idempotence.Idempotence,
	opts ...MessageHandlerOption,
) consumer.MessageHandler {
	h := &messageHandler{
		eventTracer:    eventTracer,
		logger:         logger,
		logMQ:          logMQ,
		tenantStore:    tenantStore,
		publisher:      publisher,
		retryScheduler: retryScheduler,
		retryBackoff:   retryBackoff,
		retryMaxLimit:  retryMaxLimit,
		idempotence:    idempotence,
	}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

func (h *messageHandler) Handle(ctx context.Context, msg *mqs.Message) error {
	task := models.DeliveryTask{}

	if err := task.FromMessage(msg); err != nil {
		return h.handleError(msg, &PreDeliveryError{err: err})
	}

	h.logger.Ctx(ctx).Debug("processing delivery task",
		zap.String("event_id", task.Event.ID),
		zap.String("tenant_id", task.Event.TenantID),
		zap.String("destination_id", task.DestinationID),
		zap.Int("attempt", task.Attempt))

	destination, err := h.ensurePublishableDestination(ctx, task)
	if err != nil {
		return h.handleError(msg, &PreDeliveryError{err: err})
	}

	executed := false
	idempotencyKey := idempotencyKeyFromDeliveryTask(task)
	err = h.idempotence.Exec(ctx, idempotencyKey, func(ctx context.Context) error {
		executed = true
		return h.doHandle(ctx, task, destination)
	})
	if err == nil && !executed {
		h.logger.Ctx(ctx).Debug("delivery task skipped (idempotent)",
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", task.DestinationID),
			zap.Int("attempt", task.Attempt),
			zap.Bool("manual", task.Manual),
			zap.String("idempotency_key", idempotencyKey))
	}
	return h.handleError(msg, err)
}

func (h *messageHandler) handleError(msg *mqs.Message, err error) error {
	shouldNack := h.shouldNackError(err)
	if shouldNack {
		msg.Nack()
	} else {
		msg.Ack()
	}

	// Don't return error for expected cases
	var preErr *PreDeliveryError
	if errors.As(err, &preErr) {
		if errors.Is(preErr.err, tenantstore.ErrDestinationDeleted) || errors.Is(preErr.err, errDestinationDisabled) || errors.Is(preErr.err, errDestinationExpired) || errors.Is(preErr.err, errDestinationTypeOff) {
			return nil
		}
	}
	// Attempt errors from a destination's publish call (webhook 5xx, timeout,
	// refused, etc.) are expected operational outcomes. Ack semantics are
	// already decided above; the failure is captured in the delivery.attempted
	// line, the ClickHouse log entry, and the scheduled retry. Suppress
	// propagation so the consumer doesn't log them as unexpected handler errors.
	if atmErr, ok := err.(*AttemptError); ok {
		var pubErr *destregistry.ErrDestinationPublishAttempt
		if errors.As(atmErr.err, &pubErr) {
			return nil
		}
	}
	return err
}

// retryOutcome defers the retry-scheduling decisions taken during an attempt
// so logDeliveryResult can fold them into the one delivery.attempted line.
type retryOutcome struct {
	scheduled      bool
	backoff        time.Duration
	retryAfter     time.Duration
	scheduleFailed bool
	canceled       bool
	cancelFailed   bool

	nonRetryable     bool
	skipFailureCount bool
	maxRetries       int
}

func (h *messageHandler) doHandle(ctx context.Context, task models.DeliveryTask, destination *models.Destination) error {
	_, span := h.eventTracer.Deliver(ctx, &task, destination)
	defer span.End()

	attemptStart := time.Now()
	attempt, err := h.publisher.PublishEvent(destregistry.WithMessageID(ctx, task.MessageID), destination, &task.Event)
	attemptDuration := time.Since(attemptStart)

	var retry retryOutcome
	retryBackoff, maxRetries := h.retryPolicy(destination.Type)
	retry.maxRetries = maxRetries

	if err != nil {
		// If attempt is nil, it means no attempt was made.
		// This is an unexpected error and considered a pre-delivery error.
		if attempt == nil {
			return &PreDeliveryError{err: err}
		}

		// Record delivery failure for metrics
		if recorder, ok := span.(interface{ RecordDeliveryResult(bool) }); ok {
			recorder.RecordDeliveryResult(false)
		}

		attemptErr := &AttemptError{err: err}

		var pubErr *destregistry.ErrDestinationPublishAttempt
		if errors.As(err, &pubErr) {
			retry.nonRetryable = pubErr.NonRetryable
			retry.skipFailureCount = pubErr.SkipFailureCount
			retry.retryAfter = pubErr.RetryAfter
		}

		if h.shouldScheduleRetry(task, maxRetries, pubErr) {
			// scheduleRetry uses RetryID (tenant_id:event_id:destination_id) as the scheduler
			// task ID. The scheduler has upsert semantics: scheduling with the same ID
			// atomically replaces the existing entry (both timing and payload). This
			// means manual retries automatically override any pending automatic retry
			// without needing an explicit cancel — the new tier's delay takes effect
			// and the old scheduled retry is gone in a single operation.
			backoff, retryErr := h.scheduleRetry(ctx, task, retryBackoff, pubErr.RetryAfter, attempt.Time)
			retry.backoff = backoff
			if retryErr != nil {
				retry.scheduleFailed = true
				return h.logDeliveryResult(ctx, &task, destination, attempt, attemptStart, attemptDuration, retry, errors.Join(err, retryErr))
			}
			retry.scheduled = true
		} else if task.Manual {
			// Budget exhausted, not eligible or non-retryable — cancel any lingering scheduled retry.
			// Unlike the case above, there's no new retry to schedule so we must
			// explicitly cancel to prevent a stale automatic retry from firing.
			if cancelErr := h.retryScheduler.Cancel(ctx, models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID)); cancelErr == nil {
				retry.canceled = true
			} else {
				retry.cancelFailed = true
			}
		}
		return h.logDeliveryResult(ctx, &task, destination, attempt, attemptStart, attemptDuration, retry, attemptErr)
	}

	// Record delivery success for metrics
	if recorder, ok := span.(interface{ RecordDeliveryResult(bool) }); ok {
		recorder.RecordDeliveryResult(true)
	}

	// Handle successful delivery
	if task.Manual {
		if cancelErr := h.retryScheduler.Cancel(ctx, models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID)); cancelErr != nil {
			retry.cancelFailed = true
			h.logger.Ctx(ctx).Error("failed to cancel scheduled retry",
				zap.Error(cancelErr),
				zap.String("attempt_id", attempt.ID),
				zap.String("event_id", task.Event.ID),
				zap.String("tenant_id", task.Event.TenantID),
				zap.String("destination_id", destination.ID),
				zap.String("destination_type", destination.Type),
				zap.String("retry_id", models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID)))
			return h.logDeliveryResult(ctx, &task, destination, attempt, attemptStart, attemptDuration, retry, cancelErr)
		}
		retry.canceled = true
	}
	return h.logDeliveryResult(ctx, &task, destination, attempt, attemptStart, attemptDuration, retry, nil)
}

func (h *messageHandler) logDeliveryResult(ctx context.Context, task *models.DeliveryTask, destination *models.Destination, attempt *models.Attempt, attemptStart time.Time, attemptDuration time.Duration, retry retryOutcome, err error) error {
	logger := h.logger.Ctx(ctx)

	attempt.TenantID = task.Event.TenantID
	attempt.AttemptNumber = task.Attempt
	attempt.Manual = task.Manual

	fields := []zap.Field{
		zap.String("attempt_id", attempt.ID),
		zap.String("event_id", task.Event.ID),
		zap.String("tenant_id", task.Event.TenantID),
		zap.String("topic", task.Event.Topic),
		zap.String("destination_id", destination.ID),
		zap.String("destination_type", destination.Type),
		zap.String("attempt_status", attempt.Status),
		zap.String("attempt_code", attempt.Code),
		zap.Int("attempt_number", task.Attempt),
		zap.Int("attempt_max", retry.maxRetries+1),
		zap.Bool("manual", task.Manual),
		zap.Bool("eligible_for_retry", task.Event.EligibleForRetry),
		zap.Time("attempt_started_at", attemptStart),
		zap.Int64("attempt_duration_ms", attemptDuration.Milliseconds()),
		zap.String("retry_id", models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID)),
		zap.Bool("retry_scheduled", retry.scheduled),
		zap.Bool("retry_canceled", retry.canceled),
	}
	if retry.scheduled {
		fields = append(fields, zap.Int64("retry_backoff_ms", retry.backoff.Milliseconds()))
		if retry.retryAfter > 0 {
			fields = append(fields, zap.Int64("retry_after_ms", retry.retryAfter.Milliseconds()))
		}
	}
	if retry.scheduleFailed {
		fields = append(fields, zap.Bool("retry_schedule_failed", true))
	}
	if retry.cancelFailed {
		fields = append(fields, zap.Bool("retry_cancel_failed", true))
	}
	if retry.nonRetryable {
		fields = append(fields, zap.Bool("non_retryable", true))
	}
	logger.Info("delivery.attempted", fields...)

	logEntry := models.LogEntry{
		Event:       &task.Event,
		Attempt:     attempt,
		Destination: destination.Info(),

		AttemptMax:       retry.maxRetries + 1,
		NonRetryable:     retry.nonRetryable,
		SkipFailureCount: retry.skipFailureCount,
	}
	if logErr := h.logMQ.Publish(ctx, logEntry); logErr != nil {
		logger.Error("failed to publish attempt log",
			zap.Error(logErr),
			zap.String("attempt_id", attempt.ID),
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", destination.ID),
			zap.String("destination_type", destination.Type))
		if err != nil {
			return &PostDeliveryError{err: errors.Join(err, logErr)}
		}
		return &PostDeliveryError{err: logErr}
	}

	// If we have an AttemptError, return it as is
	var atmErr *AttemptError
	if errors.As(err, &atmErr) {
		return err
	}

	// If we have a PreDeliveryError, return it as is
	var preErr *PreDeliveryError
	if errors.As(err, &preErr) {
		return err
	}

	// For any other error, wrap it in PostDeliveryError
	if err != nil {
		return &PostDeliveryError{err: err}
	}

	return nil
}

func (h *messageHandler) shouldScheduleRetry(task models.DeliveryTask, maxRetries int, pubErr *destregistry.ErrDestinationPublishAttempt) bool {
	if !task.Event.EligibleForRetry {
		return false
	}
	if pubErr == nil || pubErr.NonRetryable {
		return false
	}
	// Attempt is 1-indexed: max attempts = 1 (initial) + maxRetries
	return task.Attempt <= maxRetries
}

func (h *messageHandler) shouldNackError(err error) bool {
	if err == nil {
		return false // Success case, always ack
	}

	// Post-delivery errors always nack: the attempt log was not published, or
	// retry scheduling or cancellation failed. Checked first because a
	// PostDeliveryError can wrap an AttemptError, which would otherwise ack.
	var postErr *PostDeliveryError
	if errors.As(err, &postErr) {
		return true
	}

	// Handle pre-delivery errors (system errors)
	var preErr *PreDeliveryError
	if errors.As(err, &preErr) {
		// Don't nack if it's a permanent error
		if errors.Is(preErr.err, tenantstore.ErrDestinationDeleted) || errors.Is(preErr.err, errDestinationDisabled) || errors.Is(preErr.err, errDestinationExpired) || errors.Is(preErr.err, errDestinationTypeOff) {
			return false
		}
		return true // Nack other pre-delivery errors
	}

	// Handle delivery errors
	var atmErr *AttemptError
	if errors.As(err, &atmErr) {
		return h.shouldNackDeliveryError(atmErr.err)
	}

	// For any other error type, nack for safety
	return true
}

func (h *messageHandler) shouldNackDeliveryError(err error) bool {
	// Don't nack if it's a delivery attempt error (handled by retry scheduling)
	var pubErr *destregistry.ErrDestinationPublishAttempt
	if errors.As(err, &pubErr) {
		return false
	}
	return true // Nack other delivery errors
}

// scheduleRetry schedules the next attempt after the retry schedule's delay, or
// after retryAfter (the destination's Retry-After) when that is longer.
func (h *messageHandler) scheduleRetry(ctx context.Context, task models.DeliveryTask, retryBackoff backoff.Backoff, retryAfter time.Duration, attemptTime time.Time) (time.Duration, error) {
	// Attempt is 1-indexed; backoff schedule is 0-indexed.
	// Clamp to 0 to safely handle any leftover Attempt=0 in-flight tasks.
	backoffDuration := max(retryBackoff.Duration(max(task.Attempt-1, 0)), retryAfter)

	retryTask := RetryTaskFromDeliveryTask(task, attemptTime)
	retryTaskStr, err := retryTask.ToString()
	if err != nil {
		return backoffDuration, err
	}

	if err := h.retryScheduler.Schedule(ctx, retryTaskStr, backoffDuration, scheduler.WithTaskID(models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID))); err != nil {
		h.logger.Ctx(ctx).Error("failed to schedule retry",
			zap.Error(err),
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", task.DestinationID),
			zap.Int("attempt", task.Attempt),
			zap.Duration("backoff", backoffDuration))
		return backoffDuration, err
	}

	return backoffDuration, nil
}

// ensurePublishableDestination ensures that the destination exists and is in a publishable state.
// Returns an error if the destination is not found, deleted, disabled, or any other state that
// would prevent publishing.
func (h *messageHandler) ensurePublishableDestination(ctx context.Context, task models.DeliveryTask) (*models.Destination, error) {
	destination, err := h.tenantStore.RetrieveDestination(ctx, task.Event.TenantID, task.DestinationID)
	if err != nil {
		logger := h.logger.Ctx(ctx)
		fields := []zap.Field{
			zap.Error(err),
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", task.DestinationID),
		}

		if errors.Is(err, tenantstore.ErrDestinationDeleted) {
			logger.Debug("destination deleted", fields...)
		} else {
			// Unexpected errors like DB connection issues
			logger.Error("failed to retrieve destination", fields...)
		}
		return nil, err
	}
	if destination == nil {
		h.logger.Ctx(ctx).Debug("destination not found",
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", task.DestinationID))
		return nil, tenantstore.ErrDestinationNotFound
	}
	if destination.DisabledAt != nil {
		h.logger.Ctx(ctx).Debug("skipping disabled destination",
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", destination.ID),
			zap.String("destination_type", destination.Type),
			zap.Time("disabled_at", *destination.DisabledAt))
		return nil, errDestinationDisabled
	}
	if destination.IsExpired(time.Now()) {
		h.logger.Ctx(ctx).Debug("skipping expired destination",
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", destination.ID),
			zap.String("destination_type", destination.Type),
			zap.Time("expires_at", *destination.ExpiresAt))
		return nil, errDestinationExpired
	}
	if _, excluded := h.excludedTypes[destination.Type]; excluded {
		h.logger.Ctx(ctx).Debug("skipping excluded destination type",
			zap.String("event_id", task.Event.ID),
			zap.String("tenant_id", task.Event.TenantID),
			zap.String("destination_id", destination.ID),
			zap.String("destination_type", destination.Type))
		return nil, errDestinationTypeOff
	}
	return destination, nil
}
