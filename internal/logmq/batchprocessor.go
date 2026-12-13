package logmq

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hookdeck/outpost/internal/alert"
	"github.com/hookdeck/outpost/internal/batcher"
	"github.com/hookdeck/outpost/internal/logging"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/opevents"
	"github.com/hookdeck/outpost/internal/rediskey"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// ErrInvalidLogEntry is returned when a LogEntry is missing required fields.
var ErrInvalidLogEntry = errors.New("invalid log entry: both event and attempt are required")

// emitTimeout caps a single sink send. It is the system's definition of the
// worst acceptable send latency, and it bounds each entry goroutine's
// lifetime: in-flight work steady-states at arrival rate × this timeout even
// when every send is stuck, and the shutdown drain is bounded by it. Anything
// slower fails into the nack/redelivery path.
const emitTimeout = 5 * time.Second

// insertTimeout caps one log store write.
const insertTimeout = 30 * time.Second

// Default backoff between retries of a failed log store write: the first wait,
// doubling up to the cap.
const (
	writeRetryInitialDelay = time.Second
	writeRetryMaxDelay     = 30 * time.Second
)

// LogStore defines the interface for persisting log entries.
// This is a consumer-defined interface containing only what logmq needs.
type LogStore interface {
	InsertMany(ctx context.Context, entries []*models.LogEntry) error
}

// AlertEvaluator evaluates one delivery attempt against the destination's
// failure history and returns the tracker's verdict as data. Acting on the
// verdict (opevents, auto-disable, replay dedup) is owned by the batch
// processor.
type AlertEvaluator interface {
	Evaluate(ctx context.Context, attempt alert.Attempt) (alert.Evaluation, error)
	// SignalsEnabled reports whether any alert signal can ever fire. When
	// false, Evaluate is a stateless no-op, so the pipeline skips the replay
	// gate (there is no streak or verdict to protect from replays).
	SignalsEnabled() bool
}

// DestinationDisabler disables destinations that hit the auto-disable
// threshold.
type DestinationDisabler interface {
	DisableDestination(ctx context.Context, tenantID, destinationID string) error
}

// ReplayGate is the split-phase idempotence pair the pipeline uses as the
// per-attempt replay gate: Processed is checked before eval, MarkProcessed
// lands after delivery. Split-phase means no in-flight conflict detection —
// concurrent duplicates both run and may both emit (tolerated: opevents are
// at-least-once). Satisfied by idempotence.Idempotence.
type ReplayGate interface {
	Processed(ctx context.Context, key string) (bool, error)
	MarkProcessed(ctx context.Context, key string) error
}

// SuppressionWindow wraps one send in a keyed dedup window: within the window
// the send is skipped and counts as delivered. Satisfied by
// redisSuppressionWindow.
type SuppressionWindow interface {
	Exec(ctx context.Context, key string, exec func(context.Context) error) error
}

// AlertPipeline groups the post-persist alert pipeline: evaluate the attempt,
// act on the verdict (disable, opevents), and dedup replays. Evaluator,
// Emitter, and ProcessedIdemp are always required — "alerting off" is
// expressed by config (signals disabled, no topics subscribed), never by
// absent deps.
type AlertPipeline struct {
	// Evaluator is the alert tracker. Required.
	Evaluator AlertEvaluator
	// Emitter delivers the operator events. Required.
	Emitter opevents.Emitter
	// Disabler auto-disables a destination when the 100% threshold is crossed.
	// Nil disables auto-disable.
	Disabler DestinationDisabler
	// ProcessedIdemp is the per-attempt replay gate: a replay of a fully
	// processed failed attempt is skipped instead of re-counting/re-alerting.
	// Required.
	ProcessedIdemp ReplayGate
	// ExhaustedIdemp is the per-(tenant,destination) suppression window for
	// exhausted-retries alerts: at most one alert per destination within the
	// window, regardless of which events exhaust. Nil means no suppression
	// (alert on every exhaustion).
	ExhaustedIdemp SuppressionWindow
}

// BatchProcessorConfig configures the batch processor.
type BatchProcessorConfig struct {
	ItemCountThreshold int
	DelayThreshold     time.Duration
	// EmitTimeout is a test-only override for the per-send timeout; zero means
	// the emitTimeout default. Production always runs the default.
	EmitTimeout time.Duration
	// WriteRetryWindow is how long a failed log store write is retried, with
	// exponential backoff, before the batch's messages are nacked. The
	// consumer is held back while a batch retries (one flush at a time), so a
	// brief log store outage costs the queue no redeliveries. Zero nacks on
	// the first failure.
	//
	// Every message in the batch stays unacknowledged for up to this long plus
	// one write timeout, so keep it below the log queue's visibility timeout,
	// ack deadline or lock duration (60s by default on SQS, GCP Pub/Sub,
	// Azure Service Bus and NATS), or RabbitMQ's consumer_timeout.
	WriteRetryWindow time.Duration
	// WriteRetryInitialDelay and WriteRetryMaxDelay are test-only overrides
	// for the backoff between write retries; zero means the defaults (1s,
	// doubling up to 30s).
	WriteRetryInitialDelay time.Duration
	WriteRetryMaxDelay     time.Duration
}

// BatchProcessor batches log entries and writes them to the log store, then
// runs the alert pipeline per entry on its own goroutine — dispatch-and-move-on,
// so a slow eval or sink send never blocks persistence of the next batch.
//
// Entries process in no particular order, including within a destination: the
// consecutive-failure count tolerates approximate order (its store is a set of
// attempt IDs, so counting is idempotent and commutative; only a success/
// failure race around the reset can skew it), and per-process ordering was
// cosmetic anyway with multiple logmq replicas interleaving a destination's
// attempts. See the discussion on the parallelism RFC.
type BatchProcessor struct {
	ctx         context.Context
	logger      *logging.Logger
	logStore    LogStore
	alerts      AlertPipeline
	batcher     *batcher.Batcher[*mqs.Message]
	emitTimeout time.Duration
	// writeRetryWindow, writeRetryInitialDelay and writeRetryMaxDelay bound
	// the retries of a failed log store write; see BatchProcessorConfig.
	writeRetryWindow       time.Duration
	writeRetryInitialDelay time.Duration
	writeRetryMaxDelay     time.Duration
	// alertsEnabled and emitsAttemptEvents are derived once from the pipeline's
	// static config. alertsEnabled=false skips the replay gate on the failed
	// path (nothing to protect); both false skips per-entry work entirely.
	alertsEnabled      bool
	emitsAttemptEvents bool
	// inflight tracks entry goroutines so Shutdown can drain them. Each is
	// bounded by emitTimeout, so the wait is bounded too.
	inflight     sync.WaitGroup
	shutdownOnce sync.Once
	// stopRetry is closed by StopRetrying: no failed write is retried after
	// it, and a wait between retries ends at once.
	stopRetry     chan struct{}
	stopRetryOnce sync.Once
}

// NewBatchProcessor creates a new batch processor for log entries.
func NewBatchProcessor(ctx context.Context, logger *logging.Logger, logStore LogStore, alerts AlertPipeline, cfg BatchProcessorConfig) (*BatchProcessor, error) {
	if alerts.Evaluator == nil {
		return nil, errors.New("logmq: AlertPipeline requires an Evaluator")
	}
	if alerts.Emitter == nil {
		return nil, errors.New("logmq: AlertPipeline requires an Emitter")
	}
	if alerts.ProcessedIdemp == nil {
		return nil, errors.New("logmq: AlertPipeline requires a ProcessedIdemp")
	}
	bp := &BatchProcessor{
		ctx:         ctx,
		logger:      logger,
		logStore:    logStore,
		alerts:      alerts,
		emitTimeout: cfg.EmitTimeout,
	}
	if bp.emitTimeout <= 0 {
		bp.emitTimeout = emitTimeout
	}
	bp.stopRetry = make(chan struct{})
	bp.writeRetryWindow = max(cfg.WriteRetryWindow, 0)
	bp.writeRetryInitialDelay = cfg.WriteRetryInitialDelay
	if bp.writeRetryInitialDelay <= 0 {
		bp.writeRetryInitialDelay = writeRetryInitialDelay
	}
	bp.writeRetryMaxDelay = cfg.WriteRetryMaxDelay
	if bp.writeRetryMaxDelay <= 0 {
		bp.writeRetryMaxDelay = writeRetryMaxDelay
	}
	bp.alertsEnabled = alerts.Evaluator.SignalsEnabled()
	bp.emitsAttemptEvents = alerts.Emitter.Enabled(opevents.TopicAttemptSuccess) ||
		alerts.Emitter.Enabled(opevents.TopicAttemptFailed)

	// One flush at a time: an Add that fills a batch waits for the previous
	// write, which holds back the consumer while the log store is slow.
	b, err := batcher.New(batcher.Config{
		MaxItems:    max(cfg.ItemCountThreshold, 0), // negative: no count limit, as before
		MaxWait:     cfg.DelayThreshold,
		MaxInFlight: 1,
	}, func(flushCtx context.Context, msgs []*mqs.Message) { bp.processBatch(flushCtx, msgs) })
	if err != nil {
		return nil, err
	}

	bp.batcher = b
	return bp, nil
}

// Add adds a message to the batch.
func (bp *BatchProcessor) Add(ctx context.Context, msg *mqs.Message) error {
	return bp.batcher.Add(ctx, msg)
}

// StopRetrying ends write retries: a batch waiting to retry a failed write is
// nacked now, and a later failure is nacked on the first try. Call it as soon
// as shutdown begins, before waiting for consumers. A handler blocked in Add
// behind a retrying batch holds its consumer, and so the whole shutdown, for
// up to the retry window otherwise; Shutdown itself runs only after the
// consumers have stopped. Idempotent.
func (bp *BatchProcessor) StopRetrying() {
	bp.stopRetryOnce.Do(func() { close(bp.stopRetry) })
}

// Shutdown gracefully shuts down the batch processor: the batcher first
// (flushes pending batches, which may still dispatch entry goroutines), then
// the in-flight entries drain. Every dispatched message reaches a terminal
// state before Shutdown returns, and the drain is bounded by emitTimeout.
// Idempotent.
func (bp *BatchProcessor) Shutdown() {
	bp.shutdownOnce.Do(func() {
		bp.StopRetrying()
		bp.batcher.Close()
		bp.inflight.Wait()
	})
}

// processBatch processes a batch of messages. flushCtx is canceled when the
// batcher closes; it only cuts short the wait between write retries.
func (bp *BatchProcessor) processBatch(flushCtx context.Context, msgs []*mqs.Message) {
	logger := bp.logger.Ctx(bp.ctx)
	logger.Debug("processing batch", zap.Int("message_count", len(msgs)))

	entries := make([]*models.LogEntry, 0, len(msgs))
	validMsgs := make([]*mqs.Message, 0, len(msgs))
	seenAttempts := make(map[string]struct{}, len(msgs))

	for _, msg := range msgs {
		entry := &models.LogEntry{}
		if err := entry.FromMessage(msg); err != nil {
			logger.Error("failed to parse log entry",
				zap.Error(err),
				zap.String("message_id", msg.LoggableID))
			msg.Nack()
			continue
		}

		// Validate that both Event and Attempt are present.
		// The logstore requires both for data consistency.
		if entry.Event == nil || entry.Attempt == nil {
			fields := []zap.Field{
				zap.Bool("has_event", entry.Event != nil),
				zap.Bool("has_attempt", entry.Attempt != nil),
				zap.String("message_id", msg.LoggableID),
			}
			if entry.Event != nil {
				fields = append(fields, zap.String("event_id", entry.Event.ID))
				fields = append(fields, zap.String("tenant_id", entry.Event.TenantID))
			}
			if entry.Attempt != nil {
				fields = append(fields, zap.String("attempt_id", entry.Attempt.ID))
				fields = append(fields, zap.String("tenant_id", entry.Attempt.TenantID))
			}
			logger.Error("invalid log entry: both event and attempt are required", fields...)
			msg.Nack()
			continue
		}

		// Dedup duplicate copies of the same attempt within the batch
		// (at-least-once redelivery, producer re-publish — possibly under
		// different MQ message IDs). Copies are byte-identical, so the
		// duplicate is acked immediately; the at-least-once guarantee rides
		// on the kept copy, which stays un-acked until persisted.
		if _, ok := seenAttempts[entry.Attempt.ID]; ok {
			logger.Debug("duplicate log entry in batch",
				zap.String("message_id", msg.LoggableID),
				zap.String("attempt_id", entry.Attempt.ID),
				zap.String("event_id", entry.Event.ID),
				zap.String("tenant_id", entry.Event.TenantID))
			msg.Ack()
			continue
		}
		seenAttempts[entry.Attempt.ID] = struct{}{}

		logger.Debug("added to batch",
			zap.String("message_id", msg.LoggableID),
			zap.String("event_id", entry.Event.ID),
			zap.String("attempt_id", entry.Attempt.ID),
			zap.String("tenant_id", entry.Event.TenantID))

		entries = append(entries, entry)
		validMsgs = append(validMsgs, msg)
	}

	// Nothing valid to insert
	if len(entries) == 0 {
		return
	}

	insertStart := time.Now()
	tries, err := bp.insertWithRetry(flushCtx, entries)
	if err != nil {
		logger.Error("failed to insert log entries",
			zap.Error(err),
			zap.Int("entry_count", len(entries)),
			zap.Int("tries", tries),
			zap.Int64("insert_duration_ms", time.Since(insertStart).Milliseconds()))
		for _, msg := range validMsgs {
			msg.Nack()
		}
		return
	}

	logger.Info("batch persisted",
		zap.Int("count", len(validMsgs)),
		zap.Int("tries", tries),
		zap.Int64("insert_duration_ms", time.Since(insertStart).Milliseconds()))

	// Spawn one goroutine per persisted entry and return — the batch loop
	// never waits on eval or delivery. In-flight goroutines are bounded by
	// arrival rate × emitTimeout (each lives at most about one send latency),
	// and every fetched message reaches ack/nack well inside the broker's
	// visibility window.
	for i, entry := range entries {
		// A pipeline that can't produce anything (every alert signal off and
		// no attempt topic subscribed): persisted is terminal.
		if !bp.alertsEnabled && !bp.emitsAttemptEvents {
			validMsgs[i].Ack()
			continue
		}

		// Graceful nil: skip alert eval if no destination.
		// This only happens during the initial migration when older deliverymq
		// instances haven't been updated to populate LogEntry.Destination yet.
		// Can be removed after v1.0.
		if entry.Destination == nil {
			validMsgs[i].Ack()
			continue
		}

		msg := validMsgs[i]
		bp.inflight.Go(func() {
			bp.processEntry(bp.ctx, entry, msg)
		})
	}
}

// insertWithRetry writes entries to the log store. A failed write is retried
// with exponential backoff while the next try can start inside
// writeRetryWindow, measured from the first failure, so a log store that is
// briefly unavailable (a restart, a failover) does not spend the messages'
// redeliveries in milliseconds and dead-letter them. It gives up early when
// the processor's context ends or the batcher closes (shutdown). It returns
// the number of writes tried and the last error.
func (bp *BatchProcessor) insertWithRetry(flushCtx context.Context, entries []*models.LogEntry) (int, error) {
	logger := bp.logger.Ctx(bp.ctx)
	delay := bp.writeRetryInitialDelay
	var firstFailure time.Time
	for tries := 1; ; tries++ {
		insertCtx, cancel := context.WithTimeout(bp.ctx, insertTimeout)
		err := bp.logStore.InsertMany(insertCtx, entries)
		cancel()
		if err == nil {
			if tries > 1 {
				logger.Info("log store write succeeded after retry",
					zap.Int("tries", tries),
					zap.Int("entry_count", len(entries)),
					zap.Int64("retry_duration_ms", time.Since(firstFailure).Milliseconds()))
			}
			return tries, nil
		}
		if tries == 1 {
			firstFailure = time.Now()
		}
		if bp.writeRetryWindow <= 0 || time.Since(firstFailure)+delay > bp.writeRetryWindow {
			return tries, err
		}
		select {
		case <-bp.stopRetry:
			return tries, err
		default:
		}

		logger.Warn("log store write failed, retrying",
			zap.Error(err),
			zap.Int("tries", tries),
			zap.Int("entry_count", len(entries)),
			zap.Duration("retry_in", delay))
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-flushCtx.Done():
			timer.Stop()
			return tries, err
		case <-bp.ctx.Done():
			timer.Stop()
			return tries, err
		case <-bp.stopRetry:
			timer.Stop()
			return tries, err
		}
		delay = min(delay*2, bp.writeRetryMaxDelay)
	}
}

// processEntry runs the alert pipeline for one persisted entry and owns the
// message's terminal state: evaluate the attempt, act on the verdict (disable,
// build the operator events), deliver the events, ack/nack.
//
// A failed attempt runs inside the per-attempt processed gate, so a replay
// (MQ redelivery, producer re-publish) of a fully processed attempt is skipped
// instead of re-counting or re-alerting. The check runs BEFORE eval — a stale
// replay arriving after a success reset must not count toward the fresh
// streak. The mark lands only after the attempt's events are delivered — a
// nacked attempt re-runs in full on redelivery (counting stays correct: the
// store is idempotent per attempt ID). A success resets the tracker and emits
// attempt.success — both idempotent-enough to skip the gate (gating would cost
// one Redis key per successful attempt, the dominant traffic, to dedup a rare
// redelivery re-emit; opevents are at-least-once anyway). The gate exists for
// alert state and alert-event dedup only, so when every signal is disabled the
// failed path skips it too and just emits attempt.failed.
func (bp *BatchProcessor) processEntry(ctx context.Context, entry *models.LogEntry, msg *mqs.Message) {
	attempt := alert.Attempt{
		TenantID:         entry.Destination.TenantID,
		DestinationID:    entry.Destination.ID,
		AttemptID:        entry.Attempt.ID,
		Number:           entry.Attempt.AttemptNumber,
		Success:          entry.Attempt.Status == models.AttemptStatusSuccess,
		EligibleForRetry: entry.Event.EligibleForRetry,

		AttemptMax:       entry.AttemptMax,
		NonRetryable:     entry.NonRetryable,
		SkipFailureCount: entry.SkipFailureCount,
	}

	if attempt.Success {
		if _, err := bp.alerts.Evaluator.Evaluate(ctx, attempt); err != nil {
			bp.nackAlertFailure(ctx, err, entry, msg)
			return
		}
		success := deliveryEvent{
			event: opevents.AttemptSuccessEvent(opevents.NewAlertDestination(entry.Destination), entry.Event, entry.Attempt),
		}
		if bp.sendAll(ctx, []deliveryEvent{success}, entry) != nil {
			msg.Nack()
			return
		}
		msg.Ack()
		return
	}

	// With every alert signal off there is no streak to protect and no verdict
	// to compute, so the replay gate buys nothing — skip its two Redis round
	// trips and emit attempt.failed ungated, same at-least-once treatment as
	// attempt.success (a redelivery may re-emit; tolerated).
	if !bp.alertsEnabled {
		failed := deliveryEvent{
			event: opevents.AttemptFailedEvent(opevents.NewAlertDestination(entry.Destination), entry.Event, entry.Attempt),
		}
		if bp.sendAll(ctx, []deliveryEvent{failed}, entry) != nil {
			msg.Nack()
			return
		}
		msg.Ack()
		return
	}

	key := processedKey(attempt.AttemptID)
	processed, err := bp.alerts.ProcessedIdemp.Processed(ctx, key)
	if err != nil {
		bp.nackAlertFailure(ctx, err, entry, msg)
		return
	}
	if processed {
		msg.Ack()
		return
	}

	eval, err := bp.alerts.Evaluator.Evaluate(ctx, attempt)
	if err != nil {
		bp.nackAlertFailure(ctx, err, entry, msg)
		return
	}

	events, err := bp.plan(ctx, eval, entry)
	if err != nil {
		bp.nackAlertFailure(ctx, err, entry, msg)
		return
	}

	// Any failure nacks with nothing marked, so redelivery re-runs the attempt
	// in full — events already sent may go out again (at-least-once).
	if bp.sendAll(ctx, events, entry) != nil {
		msg.Nack()
		return
	}

	if err := bp.alerts.ProcessedIdemp.MarkProcessed(ctx, key); err != nil {
		bp.logger.Ctx(ctx).Error("failed to mark attempt processed",
			zap.Error(err),
			zap.String("attempt_id", entry.Attempt.ID),
			zap.String("destination_id", entry.Destination.ID))
		msg.Nack()
		return
	}
	msg.Ack()
}

// deliveryEvent is one operator event owed by an attempt.
type deliveryEvent struct {
	event opevents.Event
	// suppressKey is the exhausted-retries suppression window key; "" = no
	// window (emit unconditionally).
	suppressKey string
}

// sendAll delivers an attempt's events concurrently, each under the emit
// timeout; arrival order within an attempt is not guaranteed. The first
// failure is returned (the rest still run to completion or cancellation).
func (bp *BatchProcessor) sendAll(ctx context.Context, events []deliveryEvent, entry *models.LogEntry) error {
	g, gctx := errgroup.WithContext(ctx)
	for _, de := range events {
		g.Go(func() error {
			sendCtx, cancel := context.WithTimeout(gctx, bp.emitTimeout)
			defer cancel()
			if err := bp.send(sendCtx, de); err != nil {
				bp.logger.Ctx(ctx).Error("opevent delivery failed",
					zap.Error(err),
					zap.String("topic", de.event.Topic),
					zap.String("attempt_id", entry.Attempt.ID),
					zap.String("event_id", entry.Event.ID),
					zap.String("destination_id", entry.Destination.ID))
				return err
			}
			return nil
		})
	}
	return g.Wait()
}

// plan acts on an evaluation and builds the operator events owed for this
// attempt — attempt.failed always, plus disabled, consecutive_failure, and
// exhausted_retries per the verdict. They are sent concurrently, so slice
// order carries no meaning. The disable (a DB write) happens here: it's an
// action, not a notification, and it must precede event construction so the
// payloads carry the destination's latest state (disabled) — attempt.failed
// included, since they share the projection.
func (bp *BatchProcessor) plan(ctx context.Context, eval alert.Evaluation, entry *models.LogEntry) ([]deliveryEvent, error) {
	dest := opevents.NewAlertDestination(entry.Destination)
	var events []deliveryEvent

	if cf := eval.ConsecutiveFailure; cf != nil {
		if cf.Level == 100 && bp.alerts.Disabler != nil {
			// Disable is idempotent: an already-disabled destination keeps its DisabledAt.
			if err := bp.alerts.Disabler.DisableDestination(ctx, dest.TenantID, dest.ID); err != nil {
				return nil, fmt.Errorf("failed to disable destination: %w", err)
			}

			// The payload carries the destination's latest state: disabled.
			now := time.Now()
			dest.DisabledAt = &now

			bp.logger.Ctx(ctx).Audit("destination disabled",
				zap.String("attempt_id", entry.Attempt.ID),
				zap.String("event_id", entry.Event.ID),
				zap.String("tenant_id", dest.TenantID),
				zap.String("destination_id", dest.ID),
				zap.String("destination_type", dest.Type))

			events = append(events, deliveryEvent{
				event: opevents.DestinationDisabledEvent(dest, entry.Event, entry.Attempt, now),
			})
		}

		events = append(events, deliveryEvent{
			event: opevents.ConsecutiveFailureEvent(dest, entry.Event, entry.Attempt,
				cf.Failures, cf.Max, cf.Level),
		})
	}

	if eval.RetriesExhausted {
		de := deliveryEvent{
			event: opevents.ExhaustedRetriesEvent(dest, entry.Event, entry.Attempt),
		}
		if bp.alerts.ExhaustedIdemp != nil {
			de.suppressKey = exhaustedRetriesKey(dest.TenantID, dest.ID)
		}
		events = append(events, de)
	}

	events = append(events, deliveryEvent{
		event: opevents.AttemptFailedEvent(dest, entry.Event, entry.Attempt),
	})

	return events, nil
}

// send emits one event, inside the event's suppression window when it has
// one. A suppressed duplicate (Exec skips the emit) counts as delivered. The
// emitter owns the delivery audit log — it fires iff an event actually went
// out, so filtered topics and suppressed duplicates leave no line.
func (bp *BatchProcessor) send(ctx context.Context, de deliveryEvent) error {
	// Filter before entering a suppression window. Emit also filters as a
	// boundary safeguard, but an unsubscribed event must not touch Redis or
	// turn a suppression failure into a delivery failure for an event that
	// would never be sent.
	if !bp.alerts.Emitter.Enabled(de.event.Topic) {
		return nil
	}

	emit := func(ctx context.Context) error {
		return bp.alerts.Emitter.Emit(ctx, de.event)
	}
	if de.suppressKey == "" {
		return emit(ctx)
	}
	return bp.alerts.ExhaustedIdemp.Exec(ctx, de.suppressKey, emit)
}

// nackAlertFailure logs an alert-pipeline failure and nacks. InsertMany is
// idempotent (upsert by attempt ID) and a failed attempt is never marked
// processed, so redelivery re-evaluates and re-emits — events already sent may
// go out again (at-least-once).
func (bp *BatchProcessor) nackAlertFailure(ctx context.Context, err error, entry *models.LogEntry, msg *mqs.Message) {
	bp.logger.Ctx(ctx).Error("alert processing failed",
		zap.Error(err),
		zap.String("attempt_id", entry.Attempt.ID),
		zap.String("event_id", entry.Event.ID),
		zap.String("destination_id", entry.Destination.ID))
	msg.Nack()
}

// processedKey is the per-attempt replay gate key. Format is stable — changing
// it re-processes in-window replays.
func processedKey(attemptID string) string {
	return "logmq:processed:" + attemptID
}

// exhaustedRetriesKey is the per-(tenant,destination) suppression key for
// exhausted-retries alerts. Tenant scoping prevents cross-tenant collisions on
// user-supplied destination IDs. Format is stable — changing it resets live
// windows.
func exhaustedRetriesKey(tenantID, destinationID string) string {
	return "opevents:exhausted:" + rediskey.IDs(tenantID, destinationID)
}
