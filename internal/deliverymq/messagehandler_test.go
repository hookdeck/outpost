package deliverymq_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/backoff"
	"github.com/hookdeck/outpost/internal/deliverymq"
	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/idempotence"
	"github.com/hookdeck/outpost/internal/idgen"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/tenantstore"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageHandler_DestinationGetterError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Event is NOT eligible for retry
	// - Destination lookup fails with error (system error in destination getter)
	// - Should be nacked (let system retry)
	// - Should NOT use retry scheduler

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(false), // not eligible for retry
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{err: errors.New("destination lookup failed")}
	retryScheduler := newMockRetryScheduler()

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		newMockLogPublisher(nil),
		destGetter,
		newMockPublisher(nil), // won't be called due to early error
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)

	// Wait a bit for any goroutines
	time.Sleep(50 * time.Millisecond)

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked on system error")
	assert.False(t, mockMsg.acked, "message should not be acked on system error")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled for system error")
}

func TestMessageHandler_DestinationNotFound(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Destination lookup returns nil, nil (not found)
	// - Should return error
	// - Message should be nacked (no retry)
	// - No retry should be scheduled

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true), // even with retry enabled
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: nil, err: nil} // destination not found
	retryScheduler := newMockRetryScheduler()
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		newMockPublisher(nil), // won't be called
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked when destination not found")
	assert.False(t, mockMsg.acked, "message should not be acked when destination not found")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_DestinationDeleted(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Destination lookup returns ErrDestinationDeleted
	// - Should return error but ack message (no retry needed)
	// - No retry should be scheduled

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true), // even with retry enabled
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{err: tenantstore.ErrDestinationDeleted}
	retryScheduler := newMockRetryScheduler()
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		newMockPublisher(nil), // won't be called
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.False(t, mockMsg.nacked, "message should not be nacked when destination is deleted")
	assert.True(t, mockMsg.acked, "message should be acked when destination is deleted")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_PublishError_EligibleForRetry(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish fails with a publish error
	// - Event is eligible for retry and under max attempts
	// - Should schedule retry and ack

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 429"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 429",
		},
	}
	publisher := newMockPublisher([]error{publishErr})
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.False(t, mockMsg.nacked, "message should not be nacked when scheduling retry")
	assert.True(t, mockMsg.acked, "message should be acked when scheduling retry")
	assert.Len(t, retryScheduler.schedules, 1, "retry should be scheduled")
	assert.Equal(t, models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID), retryScheduler.taskIDs[0],
		"should use GetRetryID for task ID")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	var scheduled deliverymq.RetryTask
	require.NoError(t, scheduled.FromString(retryScheduler.schedules[0]))
	assert.True(t, logPublisher.entries[0].Attempt.Time.Equal(scheduled.AttemptTime))
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status, "delivery status should be Failed")
}

func TestMessageHandler_MessageIDReachesPublisherAndRetry(t *testing.T) {
	t.Parallel()
	destination := testutil.DestinationFactory.Any(testutil.DestinationFactory.WithType("webhook"))
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(destination.TenantID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{&destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 500"),
		Provider: "webhook",
		Data:     map[string]interface{}{"error": "publish_failed"},
	}})
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		newMockLogPublisher(nil),
		&mockDestinationGetter{dest: &destination},
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	task := models.NewDeliveryTask(event, destination.ID)
	_, msg := newDeliveryMockMessage(task)
	require.NoError(t, handler.Handle(context.Background(), msg))

	require.Len(t, publisher.messageIDs, 1)
	assert.NotEmpty(t, task.MessageID)
	assert.Equal(t, task.MessageID, publisher.messageIDs[0])
	require.Len(t, retryScheduler.schedules, 1)
	var scheduled deliverymq.RetryTask
	require.NoError(t, scheduled.FromString(retryScheduler.schedules[0]))
	assert.Equal(t, task.MessageID, scheduled.ToDeliveryTask(event, 2).MessageID)
}

func TestMessageHandler_PublishError_NotEligible(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish returns ErrDestinationPublishAttempt
	// - Event is NOT eligible for retry
	// - Should ack (no retry, no nack)

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(false),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 400"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 429",
		},
	}
	publisher := newMockPublisher([]error{publishErr})
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.False(t, mockMsg.nacked, "message should not be nacked for ineligible retry")
	assert.True(t, mockMsg.acked, "message should be acked for ineligible retry")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled")
	assert.Equal(t, 1, publisher.current, "should only attempt once")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status, "delivery status should be Failed")
}

func TestMessageHandler_RetryFlow(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Message is a retry attempt (Attempt > 1)
	// - DeliveryTask contains full event data (populated by retry scheduler from logstore)
	// - Message is processed normally

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // Successful publish
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message simulating a retry
	// Full event data is now populated by retry scheduler before publishing to deliverymq
	task := models.DeliveryTask{
		Attempt:       2, // Retry attempt
		DestinationID: destination.ID,
		Event:         event, // Full event data (populated by retry scheduler)
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked on successful retry")
	assert.False(t, mockMsg.nacked, "message should not be nacked on successful retry")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled")
	assert.Equal(t, 1, publisher.current, "publish should succeed once")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	assert.Equal(t, models.AttemptStatusSuccess, logPublisher.entries[0].Attempt.Status, "delivery status should be OK")
}

func TestMessageHandler_Idempotency(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Message with same ID is processed twice
	// - Second attempt should be idempotent
	// - Should ack without publishing

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil})
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler with Redis for idempotency
	redis := testutil.CreateTestRedisClient(t)
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(redis, idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create message for idempotency check
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}

	// First attempt
	mockMsg1, msg1 := newDeliveryMockMessage(task)
	err := handler.Handle(context.Background(), msg1)
	require.NoError(t, err)
	assert.True(t, mockMsg1.acked, "first attempt should be acked")
	assert.False(t, mockMsg1.nacked, "first attempt should not be nacked")
	assert.Equal(t, 1, publisher.current, "first attempt should publish")

	// Second attempt with same task
	mockMsg2, msg2 := newDeliveryMockMessage(task)
	err = handler.Handle(context.Background(), msg2)
	require.NoError(t, err)
	assert.True(t, mockMsg2.acked, "duplicate should be acked")
	assert.False(t, mockMsg2.nacked, "duplicate should not be nacked")
	assert.Equal(t, 1, publisher.current, "duplicate should not publish again")
}

func TestMessageHandler_IdempotencyWithSystemError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - First attempt fails with system error (destination getter error)
	// - Second attempt with same message ID succeeds after error is cleared
	// - Should demonstrate that system errors don't affect idempotency

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks - destGetter will fail first, then succeed
	destGetter := newMockMultiDestinationGetter()
	destGetter.registerDestination(&destination)
	destGetter.err = errors.New("failed to get destination") // Will fail first attempt
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil})
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler with Redis for idempotency
	redis := testutil.CreateTestRedisClient(t)
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(redis, idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create retry message with full event data (populated by retry scheduler)
	task := models.DeliveryTask{
		Attempt:       2,
		DestinationID: destination.ID,
		Event:         event,
	}

	// First attempt - should fail with system error
	mockMsg1, msg1 := newDeliveryMockMessage(task)
	err := handler.Handle(context.Background(), msg1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get destination")
	assert.True(t, mockMsg1.nacked, "first attempt should be nacked")
	assert.False(t, mockMsg1.acked, "first attempt should not be acked")
	assert.Equal(t, 0, publisher.current, "publish should not be attempted")

	// Clear the error for second attempt
	destGetter.err = nil

	// Second attempt with same task - should succeed
	mockMsg2, msg2 := newDeliveryMockMessage(task)
	err = handler.Handle(context.Background(), msg2)
	require.NoError(t, err)
	assert.True(t, mockMsg2.acked, "second attempt should be acked")
	assert.False(t, mockMsg2.nacked, "second attempt should not be nacked")
	assert.Equal(t, 1, publisher.current, "publish should succeed once")
}

func TestMessageHandler_DestinationDisabled(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Destination is disabled
	// - Should be treated as a destination error (not system error)
	// - Should ack without retry or publish attempt

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
		testutil.DestinationFactory.WithDisabledAt(time.Now()),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(false),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // won't be called
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked for disabled destination")
	assert.False(t, mockMsg.nacked, "message should not be nacked for disabled destination")
	assert.Equal(t, 0, publisher.current, "should not attempt to publish to disabled destination")
	assert.Empty(t, retryScheduler.schedules, "should not schedule retry")
	assert.Empty(t, retryScheduler.canceled, "should not attempt to cancel retries")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_DestinationExpired(t *testing.T) {
	// Test scenario:
	// - Destination is expired
	// - Should be treated as a destination error (not system error)
	// - Should ack without retry or publish attempt

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
		testutil.DestinationFactory.WithExpiresAt(time.Now().Add(-time.Minute)),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(false),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // won't be called
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked for expired destination")
	assert.False(t, mockMsg.nacked, "message should not be nacked for expired destination")
	assert.Equal(t, 0, publisher.current, "should not attempt to publish to expired destination")
	assert.Empty(t, retryScheduler.schedules, "should not schedule retry")
	assert.Empty(t, retryScheduler.canceled, "should not attempt to cancel retries")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_DestinationTypeExcluded(t *testing.T) {
	// Test scenario:
	// - Destination type is excluded (MCP Events off)
	// - Should be treated as a destination error (not system error)
	// - Should ack without retry or publish attempt

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType(models.DestinationTypeMCP),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(false),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // won't be called
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
		deliverymq.WithExcludedDestinationTypes(models.DestinationTypeMCP),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked for excluded destination type")
	assert.False(t, mockMsg.nacked, "message should not be nacked for excluded destination type")
	assert.Equal(t, 0, publisher.current, "should not attempt to publish to excluded destination type")
	assert.Empty(t, retryScheduler.schedules, "should not schedule retry")
	assert.Empty(t, retryScheduler.canceled, "should not attempt to cancel retries")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_LogPublisherError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish succeeds but log publisher fails
	// - Should be treated as system error
	// - Should nack for retry

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // publish succeeds
	logPublisher := newMockLogPublisher(errors.New("log publish failed"))

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "log publish failed")

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked on log publisher error")
	assert.False(t, mockMsg.acked, "message should not be acked on log publisher error")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled for system error")
	assert.Equal(t, 1, publisher.current, "publish should succeed once")
}

func TestMessageHandler_PublishAndLogError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Both publish and log publisher fail
	// - Should join both errors
	// - Should be treated as system error
	// - Should nack for retry

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{errors.New("publish failed")})
	logPublisher := newMockLogPublisher(errors.New("log publish failed"))

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publish failed")
	assert.Contains(t, err.Error(), "log publish failed")

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked on system error")
	assert.False(t, mockMsg.acked, "message should not be acked on system error")
	assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled for system error")
	assert.Equal(t, 1, publisher.current, "publish should be attempted once")
}

func TestMessageHandler_PublishAttemptErrorAndLogError_Nacks(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish fails with a publish attempt error (eligible for retry)
	// - Log publisher also fails, so the attempt log is not published
	// - Should nack so the message is redelivered and the log published
	// - Redelivery with logmq back should publish the log, reschedule the
	//   retry under the same ID, and ack

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 503"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 503",
		},
	}
	publisher := newMockPublisher([]error{publishErr, publishErr})
	logPublisher := newMockLogPublisher(errors.New("log publish failed"))

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Attempt:       1,
	}

	// First delivery: attempt fails and the attempt log cannot be published
	mockMsg, msg := newDeliveryMockMessage(task)
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "log publish failed")
	assert.True(t, mockMsg.nacked, "message should be nacked when the attempt log is not published")
	assert.False(t, mockMsg.acked, "message should not be acked when the attempt log is not published")
	assert.Len(t, retryScheduler.schedules, 1, "retry should be scheduled")

	// Redelivery with logmq back: attempt log is published and message acked
	logPublisher.err = nil
	mockMsg2, msg2 := newDeliveryMockMessage(task)
	err = handler.Handle(context.Background(), msg2)
	require.NoError(t, err)
	assert.True(t, mockMsg2.acked, "redelivered message should be acked once the attempt log is published")
	assert.False(t, mockMsg2.nacked, "redelivered message should not be nacked")
	assert.Equal(t, 2, publisher.current, "publish should be attempted on each delivery")
	require.Len(t, logPublisher.entries, 2, "attempt log should be published on redelivery")
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[1].Attempt.Status)
	require.Len(t, retryScheduler.taskIDs, 2, "retry should be rescheduled on redelivery")
	assert.Equal(t, models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID), retryScheduler.taskIDs[0])
	assert.Equal(t, retryScheduler.taskIDs[0], retryScheduler.taskIDs[1], "retry should be rescheduled under the same ID")
}

func TestMessageHandler_AttemptErrorWithoutRetryAndLogError_Nacks(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish fails with a publish attempt error that won't be retried
	//   (event not eligible for retry, or out of retries)
	// - Log publisher also fails, so the attempt log is not published
	// - Should nack so the message is redelivered and the log published
	// - No retry should be scheduled

	tests := []struct {
		name             string
		eligibleForRetry bool
		attempt          int
	}{
		{name: "not eligible for retry", eligibleForRetry: false, attempt: 1},
		{name: "out of retries", eligibleForRetry: true, attempt: 11}, // retryMaxLimit is 10
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup test data
			tenant := models.Tenant{ID: idgen.String()}
			destination := testutil.DestinationFactory.Any(
				testutil.DestinationFactory.WithType("webhook"),
				testutil.DestinationFactory.WithTenantID(tenant.ID),
			)
			event := testutil.EventFactory.Any(
				testutil.EventFactory.WithTenantID(tenant.ID),
				testutil.EventFactory.WithDestinationID(destination.ID),
				testutil.EventFactory.WithEligibleForRetry(tt.eligibleForRetry),
			)

			// Setup mocks
			destGetter := &mockDestinationGetter{dest: &destination}
			retryScheduler := newMockRetryScheduler()
			publishErr := &destregistry.ErrDestinationPublishAttempt{
				Err:      errors.New("webhook returned 503"),
				Provider: "webhook",
				Data: map[string]interface{}{
					"error":   "publish_failed",
					"message": "webhook returned 503",
				},
			}
			publisher := newMockPublisher([]error{publishErr})
			logPublisher := newMockLogPublisher(errors.New("log publish failed"))

			// Setup message handler
			handler := deliverymq.NewMessageHandler(
				testutil.CreateTestLogger(t),
				logPublisher,
				destGetter,
				publisher,
				testutil.NewMockEventTracer(nil),
				retryScheduler,
				&backoff.ConstantBackoff{Interval: 1 * time.Second},
				10,
				idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
			)

			task := models.DeliveryTask{
				Event:         event,
				DestinationID: destination.ID,
				Attempt:       tt.attempt,
			}
			mockMsg, msg := newDeliveryMockMessage(task)

			// Handle message
			err := handler.Handle(context.Background(), msg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "log publish failed")

			// Assert behavior
			assert.True(t, mockMsg.nacked, "message should be nacked when the attempt log is not published")
			assert.False(t, mockMsg.acked, "message should not be acked when the attempt log is not published")
			assert.Empty(t, retryScheduler.schedules, "no retry should be scheduled")
			assert.Equal(t, 1, publisher.current, "publish should be attempted once")
			require.Len(t, logPublisher.entries, 1, "attempt log publish should be tried once")
			assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status)
		})
	}
}

func TestMessageHandler_ScheduleRetryError_Nacks(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish fails with a publish attempt error (eligible for retry)
	// - Scheduling the retry fails
	// - Attempt log is published
	// - Should be treated as post-delivery error and nack

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	retryScheduler.scheduleResp = []error{errors.New("failed to schedule retry")}
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 503"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 503",
		},
	}
	publisher := newMockPublisher([]error{publishErr})
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Attempt:       1,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to schedule retry")

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked on retry schedule error")
	assert.False(t, mockMsg.acked, "message should not be acked on retry schedule error")
	assert.Len(t, retryScheduler.schedules, 1, "retry scheduling should be attempted once")
	assert.Equal(t, 1, publisher.current, "publish should be attempted once")
	require.Len(t, logPublisher.entries, 1, "attempt log should be published")
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status)
}

func TestManualDelivery_Success(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Automatic delivery fails and schedules a retry
	// - Manual retry succeeds and cancels the pending retry
	// - Verifies the canceled ID matches the scheduled ID

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 500"),
		Provider: "webhook",
		Data:     map[string]interface{}{"error": "server_error"},
	}
	publisher := newMockPublisher([]error{publishErr, nil}) // first fails, second succeeds
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Step 1: Automatic delivery fails and schedules retry
	autoTask := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Manual:        false,
	}
	_, autoMsg := newDeliveryMockMessage(autoTask)
	_ = handler.Handle(context.Background(), autoMsg)

	require.Len(t, retryScheduler.taskIDs, 1, "should schedule one retry")
	scheduledRetryID := retryScheduler.taskIDs[0]

	// Step 2: Manual retry succeeds and cancels pending retry
	manualTask := models.DeliveryTask{
		Event:         event,          // Same event
		DestinationID: destination.ID, // Same destination
		Manual:        true,
	}
	mockMsg, manualMsg := newDeliveryMockMessage(manualTask)
	err := handler.Handle(context.Background(), manualMsg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked")
	assert.False(t, mockMsg.nacked, "message should not be nacked")
	assert.Equal(t, 2, publisher.current, "should publish twice (auto + manual)")
	require.Len(t, retryScheduler.canceled, 1, "should cancel pending retry")

	// Key assertion: the canceled ID must match the scheduled ID
	assert.Equal(t, scheduledRetryID, retryScheduler.canceled[0],
		"manual retry must cancel the same retry ID that was scheduled by automatic delivery")
}

func TestManualDelivery_PublishError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - A pending automatic retry exists at tier 0 (1s delay)
	// - Manual delivery (attempt 2) fails with publish error
	// - The schedule should be atomically overridden to the next tier (attempt 3)
	// - Result: exactly 1 scheduled retry at the new tier, no explicit cancel needed

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	retryID := models.RetryID(event.TenantID, event.ID, destination.ID)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 429"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 429",
		},
	}
	publisher := newMockPublisher([]error{publishErr})
	logPublisher := newMockLogPublisher(nil)

	// Seed: a pending automatic retry exists (scheduled after attempt 1 failed at tier 0 = 1s)
	retryScheduler.entries[retryID] = scheduledEntry{task: "old-retry", delay: 1 * time.Second}

	// Backoff schedule: tier N has delay (N+1)s, so we can assert the exact tier
	// by checking the delay. Attempt 2 uses backoff index 1 → tier 1 → 2s.
	retryBackoff := &backoff.ScheduledBackoff{
		Schedule: []time.Duration{1 * time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 5 * time.Second},
	}

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		retryBackoff,
		5,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message — manual retry as attempt 2
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Attempt:       2,
		Manual:        true,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked")
	assert.False(t, mockMsg.nacked, "message should not be nacked")
	assert.Equal(t, 1, publisher.current, "should attempt publish once")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status, "delivery status should be Failed")

	// Assert retry state: the old pending retry (tier 0, 1s) was atomically
	// replaced with the next tier. Attempt 2 uses backoff index 1 → 2s.
	require.Len(t, retryScheduler.entries, 1, "should have exactly 1 scheduled retry")
	entry, ok := retryScheduler.entries[retryID]
	require.True(t, ok, "scheduled retry should use the same RetryID")
	assert.NotEqual(t, "old-retry", entry.task, "old retry payload should be replaced")
	assert.Equal(t, 2*time.Second, entry.delay, "should schedule at tier 1 (2s), not tier 0 (1s)")
}

func TestManualDelivery_PublishError_BudgetExhausted(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - A pending automatic retry exists (lingering from a previous tier)
	// - Manual delivery fails with publish error but retry budget is exhausted
	// - The pending retry should be canceled, no new retry scheduled
	// - Result: empty retry state

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	retryID := models.RetryID(event.TenantID, event.ID, destination.ID)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 429"),
		Provider: "webhook",
		Data: map[string]interface{}{
			"error":   "publish_failed",
			"message": "webhook returned 429",
		},
	}
	publisher := newMockPublisher([]error{publishErr})
	logPublisher := newMockLogPublisher(nil)

	// Seed: a pending automatic retry exists (lingering from earlier failure)
	retryScheduler.entries[retryID] = scheduledEntry{task: "stale-retry", delay: 5 * time.Second}

	// Setup message handler with retryMaxLimit=3 (max attempts = 4)
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		3,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message — manual retry as attempt 4 (budget exhausted: 1 + 3 retries)
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Attempt:       4,
		Manual:        true,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	assert.Equal(t, models.AttemptStatusFailed, logPublisher.entries[0].Attempt.Status, "delivery status should be Failed")

	// Assert retry state: pending retry was canceled, nothing new scheduled
	assert.Empty(t, retryScheduler.entries, "should have no scheduled retries after budget exhaustion")
}

func TestManualDelivery_CancelError(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Manual delivery succeeds but retry cancellation fails
	// - Should be treated as post-delivery error
	// - Should nack for retry

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	retryScheduler.cancelResp = []error{errors.New("failed to cancel retry")}
	publisher := newMockPublisher([]error{nil}) // successful publish
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Manual:        true, // Manual delivery
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to cancel retry")

	// Assert behavior
	assert.True(t, mockMsg.nacked, "message should be nacked on retry cancel error")
	assert.False(t, mockMsg.acked, "message should not be acked on retry cancel error")
	assert.Equal(t, 1, publisher.current, "should publish once")
	assert.Len(t, retryScheduler.canceled, 1, "should attempt to cancel retry")
	assert.Equal(t, models.RetryID(task.Event.TenantID, task.Event.ID, task.DestinationID), retryScheduler.canceled[0], "should cancel with correct retry ID")
	require.Len(t, logPublisher.entries, 1, "should have one delivery")
	assert.Equal(t, models.AttemptStatusSuccess, logPublisher.entries[0].Attempt.Status, "delivery status should be OK despite cancel error")
}

func TestManualDelivery_DestinationDisabled(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Manual delivery to disabled destination
	// - Should be treated as pre-delivery error
	// - Should ack without attempting publish or retry cancellation

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
		testutil.DestinationFactory.WithDisabledAt(time.Now()),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
		testutil.EventFactory.WithEligibleForRetry(true), // even with retry enabled
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // won't be called
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
		Manual:        true, // Manual delivery
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked for disabled destination")
	assert.False(t, mockMsg.nacked, "message should not be nacked for disabled destination")
	assert.Equal(t, 0, publisher.current, "should not attempt to publish to disabled destination")
	assert.Empty(t, retryScheduler.schedules, "should not schedule retry")
	assert.Empty(t, retryScheduler.canceled, "should not attempt to cancel retries")
	assert.Empty(t, logPublisher.entries, "should not log delivery for pre-delivery error")
}

func TestMessageHandler_PublishSuccess(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - Publish succeeds

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil}) // Successful publish
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create and handle message
	task := models.DeliveryTask{
		Event:         event,
		DestinationID: destination.ID,
	}
	mockMsg, msg := newDeliveryMockMessage(task)

	// Handle message
	err := handler.Handle(context.Background(), msg)
	require.NoError(t, err)

	// Assert behavior
	assert.True(t, mockMsg.acked, "message should be acked on success")
	assert.False(t, mockMsg.nacked, "message should not be nacked on success")
}

func TestManualDelivery_DuplicateRetry(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - First manual retry for event+destination succeeds
	// - Second manual retry for same event+destination is requested
	// - Second retry should also execute (not be blocked by idempotency)
	//
	// Manual retries are explicit user actions and should always execute,
	// even if a previous manual retry for the same event+destination already succeeded.

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	// Setup mocks
	destGetter := &mockDestinationGetter{dest: &destination}
	retryScheduler := newMockRetryScheduler()
	publisher := newMockPublisher([]error{nil, nil}) // Both succeed
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler with Redis for idempotency
	redis := testutil.CreateTestRedisClient(t)
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(redis, idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Step 1: First manual retry succeeds
	task1 := models.NewManualDeliveryTask(event, destination.ID, 1)
	mockMsg1, msg1 := newDeliveryMockMessage(task1)
	err := handler.Handle(context.Background(), msg1)
	require.NoError(t, err)
	assert.True(t, mockMsg1.acked, "first manual retry should be acked")
	assert.Equal(t, 1, publisher.current, "first manual retry should publish")
	require.Len(t, logPublisher.entries, 1, "first manual retry should log delivery")

	// Step 2: Second manual retry for same event+destination should also execute
	task2 := models.NewManualDeliveryTask(event, destination.ID, 2)
	mockMsg2, msg2 := newDeliveryMockMessage(task2)
	err = handler.Handle(context.Background(), msg2)
	require.NoError(t, err)
	assert.True(t, mockMsg2.acked, "second manual retry should be acked")
	assert.Equal(t, 2, publisher.current, "second manual retry should also publish")
	require.Len(t, logPublisher.entries, 2, "second manual retry should also log delivery")
}

func TestMessageHandler_RetryID_MultipleDestinations(t *testing.T) {
	t.Parallel()
	// Test scenario:
	// - One event is delivered to TWO different destinations
	// - Both deliveries fail with retryable errors
	// - Each should schedule a retry with a UNIQUE task ID
	//
	// This verifies that retry scheduling works correctly when one event fans out to multiple
	// destinations. Each destination must get its own retry with a unique task ID, otherwise
	// retries overwrite each other in the scheduler and only the last destination gets retried.

	// Setup test data
	tenant := models.Tenant{ID: idgen.String()}
	destination1 := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	destination2 := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithEligibleForRetry(true),
	)

	// Setup mocks
	destGetter := newMockMultiDestinationGetter()
	destGetter.registerDestination(&destination1)
	destGetter.registerDestination(&destination2)
	retryScheduler := newMockRetryScheduler()
	publishErr := &destregistry.ErrDestinationPublishAttempt{
		Err:      errors.New("webhook returned 500"),
		Provider: "webhook",
		Data:     map[string]interface{}{"error": "server_error"},
	}
	publisher := newMockPublisher([]error{publishErr, publishErr}) // Both fail
	logPublisher := newMockLogPublisher(nil)

	// Setup message handler
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		destGetter,
		publisher,
		testutil.NewMockEventTracer(nil),
		retryScheduler,
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	// Create delivery tasks for SAME event to DIFFERENT destinations
	task1 := models.DeliveryTask{
		Event:         event,
		DestinationID: destination1.ID,
	}
	task2 := models.DeliveryTask{
		Event:         event,
		DestinationID: destination2.ID,
	}

	// Handle both messages
	_, msg1 := newDeliveryMockMessage(task1)
	_, msg2 := newDeliveryMockMessage(task2)

	_ = handler.Handle(context.Background(), msg1)
	_ = handler.Handle(context.Background(), msg2)

	// Assert: Both retries should be scheduled
	require.Len(t, retryScheduler.taskIDs, 2, "should schedule 2 retries")

	// Assert: Task IDs should be UNIQUE (this is the bug - currently they are the same)
	assert.NotEqual(t, retryScheduler.taskIDs[0], retryScheduler.taskIDs[1],
		"BUG: retry task IDs should be unique per destination, but both are: %s",
		retryScheduler.taskIDs[0])
}

func TestMessageHandler_LogEntryOmitsDestinationSecrets(t *testing.T) {
	t.Parallel()

	tenant := models.Tenant{ID: idgen.String()}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("webhook"),
		testutil.DestinationFactory.WithTenantID(tenant.ID),
	)
	destination.Credentials = models.Credentials{"secret": "secret-cred-value-xyz"}
	destination.DeliveryMetadata = models.DeliveryMetadata{"source": "secret-meta-value-xyz"}
	event := testutil.EventFactory.Any(
		testutil.EventFactory.WithTenantID(tenant.ID),
		testutil.EventFactory.WithDestinationID(destination.ID),
	)

	logPublisher := newMockLogPublisher(nil)
	handler := deliverymq.NewMessageHandler(
		testutil.CreateTestLogger(t),
		logPublisher,
		&mockDestinationGetter{dest: &destination},
		newMockPublisher(nil),
		testutil.NewMockEventTracer(nil),
		newMockRetryScheduler(),
		&backoff.ConstantBackoff{Interval: 1 * time.Second},
		10,
		idempotence.New(testutil.CreateTestRedisClient(t), idempotence.WithSuccessfulTTL(24*time.Hour)),
	)

	mockMsg, msg := newDeliveryMockMessage(models.DeliveryTask{Event: event, DestinationID: destination.ID})
	require.NoError(t, handler.Handle(context.Background(), msg))
	require.True(t, mockMsg.acked)

	require.Len(t, logPublisher.entries, 1)
	require.NotNil(t, logPublisher.entries[0].Destination)
	assert.Equal(t, destination.ID, logPublisher.entries[0].Destination.ID)

	body, err := json.Marshal(logPublisher.entries[0])
	require.NoError(t, err)
	assert.NotContains(t, string(body), "secret-cred-value-xyz")
	assert.NotContains(t, string(body), "secret-meta-value-xyz")
}
