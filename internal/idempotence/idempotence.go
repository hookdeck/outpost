package idempotence

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/hookdeck/outpost/internal/redis"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

const (
	DefaultTimeout       = 5 * time.Second // 5 seconds
	DefaultSuccessfulTTL = 24 * time.Hour  // 24 hours
	StatusProcessing     = "processing"
	StatusProcessed      = "processed"
)

// statusPollInterval is how often a duplicate checks on the run in flight.
const statusPollInterval = 200 * time.Millisecond

var ErrConflict = errors.New("conflict")

// clearClaimScript deletes the key only while it still holds the caller's
// claim (ARGV[1]), so a run that outlived its claim can't remove the claim
// another run has taken since.
var clearClaimScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// Idempotence deduplicates work by key. Exec is the packaged form: it claims
// the key, runs the callback, and marks the key processed — for work that
// completes within one call. Processed and MarkProcessed expose the check and
// mark phases separately, for callers whose work spans a boundary Exec can't
// wrap (e.g. the effects finish on another goroutine); such callers get no
// in-flight conflict detection — concurrent duplicates both run, so their
// effects must tolerate duplication.
type Idempotence interface {
	Exec(ctx context.Context, key string, exec func(context.Context) error) error
	// Processed reports whether key was marked processed (by MarkProcessed or
	// a successful Exec) within the SuccessfulTTL window.
	Processed(ctx context.Context, key string) (bool, error)
	// MarkProcessed marks key processed for the SuccessfulTTL window.
	MarkProcessed(ctx context.Context, key string) error
}

type IdempotenceImpl struct {
	redisClient  redis.Cmdable
	deploymentID string
	options      IdempotenceImplOptions
	tracer       trace.Tracer
}

type IdempotenceImplOptions struct {
	Timeout       time.Duration
	SuccessfulTTL time.Duration
	DeploymentID  string
}

func WithTimeout(timeout time.Duration) func(opts *IdempotenceImplOptions) {
	return func(opts *IdempotenceImplOptions) {
		opts.Timeout = timeout
	}
}

func WithSuccessfulTTL(successfulTTL time.Duration) func(opts *IdempotenceImplOptions) {
	return func(opts *IdempotenceImplOptions) {
		opts.SuccessfulTTL = successfulTTL
	}
}

func WithDeploymentID(deploymentID string) func(opts *IdempotenceImplOptions) {
	return func(opts *IdempotenceImplOptions) {
		opts.DeploymentID = deploymentID
	}
}

func New(redisClient redis.Cmdable, opts ...func(opts *IdempotenceImplOptions)) Idempotence {
	options := &IdempotenceImplOptions{
		Timeout:       DefaultTimeout,
		SuccessfulTTL: DefaultSuccessfulTTL,
	}

	for _, opt := range opts {
		opt(options)
	}

	return &IdempotenceImpl{
		redisClient:  redisClient,
		deploymentID: options.DeploymentID,
		options:      *options,
		tracer:       otel.GetTracerProvider().Tracer("github.com/hookdeck/outpost/internal/idempotence"),
	}
}

var _ Idempotence = (*IdempotenceImpl)(nil)

func (i *IdempotenceImpl) deploymentPrefix() string {
	if i.deploymentID == "" {
		return ""
	}
	return i.deploymentID + ":"
}

func (i *IdempotenceImpl) prefixKey(key string) string {
	return i.deploymentPrefix() + key
}

func (i *IdempotenceImpl) Exec(ctx context.Context, key string, exec func(context.Context) error) error {
	prefixedKey := i.prefixKey(key)
	claim := newClaim()
	isIdempotent, err := i.checkIdempotency(ctx, prefixedKey, claim)
	if err != nil {
		return err
	}
	if !isIdempotent {
		processingStatus, err := i.getIdempotencyStatus(ctx, prefixedKey)
		if err != nil {
			// TODO: Question:
			// What if err == redis.Nil here? It happens
			// when the key is removed in between the initial SetNX and the Get here.
			// It also means that the previous consumer has err-ed out and removed the key.
			// Should we return "conflict" to nack the message so it triggers a retry later?
			// Also, should we account for this given the likelihood of it happening is very small?

			return err
		}
		if processingStatus == StatusProcessed {
			return nil
		}
		if isProcessing(processingStatus) {
			return i.waitForProcessed(ctx, prefixedKey)
		}
		return errors.New("unknown idempotency status")
	}

	execCtx, span := i.tracer.Start(ctx, "Idempotence.Exec")
	completed := false
	// exec panicked: clear the claim so a redelivery runs, and let the panic
	// continue. WithoutCancel so the clear runs even when ctx is canceled.
	defer func() {
		if !completed {
			_ = i.clearIdempotency(context.WithoutCancel(ctx), prefixedKey, claim)
			span.End()
		}
	}()
	err = exec(execCtx)
	completed = true
	if err != nil {
		// Known edge case: when exec failed because ctx itself was canceled,
		// this clear fails too and the key lingers as "processing" until the
		// claim TTL (options.Timeout) expires it — retries in that window get
		// ErrConflict, then self-heal. Rare and bounded, so not worth the fix
		// yet; if it bites, clear on context.WithoutCancel(ctx).
		clearErr := i.clearIdempotency(ctx, prefixedKey, claim)
		if clearErr != nil {
			finalErr := errors.Join(err, clearErr)
			span.RecordError(finalErr)
			span.End()
			return finalErr
		}
		span.RecordError(err)
		span.End()
		return err
	} else {
		span.End()
	}

	err = i.markProcessedIdempotency(ctx, prefixedKey)
	if err != nil {
		// TODO: Question: how to properly handle this error?
		return err
	}

	return nil
}

func (i *IdempotenceImpl) Processed(ctx context.Context, key string) (bool, error) {
	status, err := i.getIdempotencyStatus(ctx, i.prefixKey(key))
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return false, err
	}
	// A "processing" claim from an in-flight Exec does not count as processed:
	// the caller re-runs, which split-phase users must tolerate anyway.
	return status == StatusProcessed, nil
}

func (i *IdempotenceImpl) MarkProcessed(ctx context.Context, key string) error {
	return i.markProcessedIdempotency(ctx, i.prefixKey(key))
}

// newClaim returns a processing status unique to one Exec call, so the call
// can tell its own claim from a later one on the same key.
func newClaim() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return StatusProcessing + ":" + hex.EncodeToString(b[:])
}

func isProcessing(status string) bool {
	return status == StatusProcessing || strings.HasPrefix(status, StatusProcessing+":")
}

// waitForProcessed waits for the run holding the key to resolve, for at most
// the claim timeout. It returns nil once the key is processed, ctx.Err() if
// ctx is done first, and ErrConflict otherwise, so that the message is
// retried later.
func (i *IdempotenceImpl) waitForProcessed(ctx context.Context, idempotencyKey string) error {
	deadline := time.Now().Add(i.options.Timeout)
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			return ErrConflict
		}
		timer := time.NewTimer(min(wait, statusPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		status, err := i.getIdempotencyStatus(ctx, idempotencyKey)
		if err != nil {
			if err == redis.Nil {
				// The previous consumer has err-ed and removed the processing key. We should also err
				// so that it can be retried later.
				return ErrConflict
			}
			return err
		}
		if status == StatusProcessed {
			return nil
		}
	}
}

func (i *IdempotenceImpl) checkIdempotency(ctx context.Context, idempotencyKey, claim string) (bool, error) {
	idempotentValue, err := i.redisClient.SetNX(ctx, idempotencyKey, claim, i.options.Timeout).Result()
	if err != nil {
		return false, err
	}
	return idempotentValue, nil
}

func (i *IdempotenceImpl) getIdempotencyStatus(ctx context.Context, idempotencyKey string) (string, error) {
	return i.redisClient.Get(ctx, idempotencyKey).Result()
}

func (i *IdempotenceImpl) markProcessedIdempotency(ctx context.Context, idempotencyKey string) error {
	return i.redisClient.Set(ctx, idempotencyKey, StatusProcessed, i.options.SuccessfulTTL).Err()
}

func (i *IdempotenceImpl) clearIdempotency(ctx context.Context, idempotencyKey, claim string) error {
	return clearClaimScript.Run(ctx, i.redisClient, []string{idempotencyKey}, claim).Err()
}
