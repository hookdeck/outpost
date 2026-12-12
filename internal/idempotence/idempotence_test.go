package idempotence_test

import (
	"context"
	"errors"
	"log"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hookdeck/outpost/internal/idempotence"
	"github.com/hookdeck/outpost/internal/idgen"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/util/testinfra"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newIdempotence builds an Idempotence on an in-memory Redis. Call it inside a
// synctest bubble.
func newIdempotence(t *testing.T, opts ...func(*idempotence.IdempotenceImplOptions)) idempotence.Idempotence {
	_, _, client := testutil.NewSynctestRedis(t)
	return idempotence.New(client, opts...)
}

// runInBubble runs fn as a parallel subtest on a fake clock.
func runInBubble(t *testing.T, name string, fn func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, fn)
	})
}

// The counter is atomic: countexec increments it from its own goroutine while
// the test body reads it.
func setupCountExec(_ *testing.T, ctx context.Context, timeout time.Duration, ex func() error) (exec func(context.Context) error, countexec func(count *atomic.Int64), cleanup func()) {
	execchan := make(chan struct{}, 10) // buffered to prevent blocking senders
	exec = func(_ context.Context) error {
		time.Sleep(timeout)
		select {
		case execchan <- struct{}{}:
		default: // don't block if channel is full
		}
		return ex()
	}
	cleanup = func() {
		// no-op: let channel be garbage collected
	}
	countexec = func(count *atomic.Int64) {
		for {
			select {
			case <-execchan:
				count.Add(1)
			case <-ctx.Done():
				return
			}
		}
	}
	return exec, countexec, cleanup
}

func TestIdempotence_Success(t *testing.T) {
	t.Parallel()

	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(1 * time.Second),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
	}

	runInBubble(t, "on separate keys", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec, countexec, cleanup := setupCountExec(t, ctx, 0, func() error { return nil })
		defer cleanup()
		go func() {
			i.Exec(ctx, "1", exec)
		}()
		go func() {
			i.Exec(ctx, "2", exec)
		}()
		var count atomic.Int64
		go countexec(&count)
		synctest.Wait()
		assert.EqualValues(t, 2, count.Load(), "should execute twice")
		cancel()
	})

	runInBubble(t, "when 2nd exec is within processing window", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec, countexec, cleanup := setupCountExec(t, ctx, 200*time.Millisecond, func() error { return nil })
		defer cleanup()
		key := testutil.RandomString(5)
		go func() {
			i.Exec(ctx, key, exec) // 1st exec
		}()
		synctest.Wait() // 1st exec is running
		errchan := make(chan error, 1)
		go func() {
			time.Sleep(100 * time.Millisecond)
			// A concurrent claim makes Exec wait until the 1st exec resolves.
			errchan <- i.Exec(ctx, key, exec) // 2nd exec
		}()
		var count atomic.Int64
		go countexec(&count)
		var err error
		select {
		case err = <-errchan:
		case <-time.After(2 * time.Second):
			require.Fail(t, "timeout waiting for 2nd exec")
		}
		synctest.Wait()
		assert.Nil(t, err, "should not return error")
		assert.EqualValues(t, 1, count.Load(), "should execute once")
		cancel()
	})

	runInBubble(t, "when 2nd exec is after processed", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec, countexec, cleanup := setupCountExec(t, ctx, 200*time.Millisecond, func() error { return nil })
		defer cleanup()
		key := testutil.RandomString(5)
		go func() {
			i.Exec(ctx, key, exec) // 1st exec
		}()
		errchan := make(chan error, 1)
		go func() {
			time.Sleep(500 * time.Millisecond) // wait for 1st exec to finish
			errchan <- i.Exec(ctx, key, exec)  // 2nd exec
		}()
		var count atomic.Int64
		go countexec(&count)
		var err error
		select {
		case err = <-errchan:
		case <-time.After(2 * time.Second):
			require.Fail(t, "timeout waiting for 2nd exec")
		}
		synctest.Wait()
		assert.Nil(t, err, "should not return error")
		assert.EqualValues(t, 1, count.Load(), "should execute once")
		cancel()
	})
}

func TestIdempotence_WithDeploymentID(t *testing.T) {
	t.Parallel()

	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(1 * time.Second),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
		idempotence.WithDeploymentID("dp_test_001"),
	}

	runInBubble(t, "executes successfully with deployment prefix", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		executed := false
		err := i.Exec(ctx, "test-key-1", func(ctx context.Context) error {
			executed = true
			return nil
		})

		assert.NoError(t, err)
		assert.True(t, executed, "function should have been executed")
	})

	runInBubble(t, "returns nil on duplicate execution with deployment prefix", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		key := testutil.RandomString(5)
		execCount := 0

		// First execution
		err := i.Exec(ctx, key, func(ctx context.Context) error {
			execCount++
			return nil
		})
		assert.NoError(t, err)

		// Second execution with same key should be idempotent
		err = i.Exec(ctx, key, func(ctx context.Context) error {
			execCount++
			return nil
		})
		assert.NoError(t, err)
		assert.Equal(t, 1, execCount, "function should only execute once")
	})
}

func TestIdempotence_SplitPhase(t *testing.T) {
	t.Parallel()

	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(1 * time.Second),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
	}

	runInBubble(t, "unseen key is not processed", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		processed, err := i.Processed(ctx, testutil.RandomString(5))
		require.NoError(t, err)
		assert.False(t, processed)
	})

	runInBubble(t, "MarkProcessed makes the key processed", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		key := testutil.RandomString(5)
		require.NoError(t, i.MarkProcessed(ctx, key))

		processed, err := i.Processed(ctx, key)
		require.NoError(t, err)
		assert.True(t, processed)
	})

	runInBubble(t, "successful Exec marks the key processed", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		key := testutil.RandomString(5)
		require.NoError(t, i.Exec(ctx, key, func(ctx context.Context) error { return nil }))

		processed, err := i.Processed(ctx, key)
		require.NoError(t, err)
		assert.True(t, processed)
	})

	runInBubble(t, "MarkProcessed makes Exec skip", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		key := testutil.RandomString(5)
		require.NoError(t, i.MarkProcessed(ctx, key))

		executed := false
		require.NoError(t, i.Exec(ctx, key, func(ctx context.Context) error {
			executed = true
			return nil
		}))
		assert.False(t, executed, "Exec should skip a key marked processed")
	})

	runInBubble(t, "in-flight Exec claim does not count as processed", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		key := testutil.RandomString(5)
		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- i.Exec(ctx, key, func(ctx context.Context) error {
				close(entered)
				<-release
				return nil
			})
		}()

		<-entered
		processed, err := i.Processed(ctx, key)
		require.NoError(t, err)
		assert.False(t, processed, "a processing claim is not processed")

		close(release)
		require.NoError(t, <-done)
	})

	runInBubble(t, "deployment IDs scope split-phase keys", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, redisClient := testutil.NewSynctestRedis(t)
		iA := idempotence.New(redisClient, idempotence.WithDeploymentID("dp_a"))
		iB := idempotence.New(redisClient, idempotence.WithDeploymentID("dp_b"))

		key := testutil.RandomString(5)
		require.NoError(t, iA.MarkProcessed(ctx, key))

		processed, err := iB.Processed(ctx, key)
		require.NoError(t, err)
		assert.False(t, processed, "marks must not leak across deployments")

		processed, err = iA.Processed(ctx, key)
		require.NoError(t, err)
		assert.True(t, processed)
	})
}

// A processed mark has to outlive the short processing claim and last for the
// SuccessfulTTL window, then expire. Both ways of setting it are checked.
func TestIdempotence_ProcessedMarkLastsSuccessfulTTL(t *testing.T) {
	t.Parallel()

	const successfulTTL = time.Minute
	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(1 * time.Second),
		idempotence.WithSuccessfulTTL(successfulTTL),
	}

	marks := []struct {
		name string
		mark func(ctx context.Context, i idempotence.Idempotence, key string) error
	}{
		{"MarkProcessed", func(ctx context.Context, i idempotence.Idempotence, key string) error {
			return i.MarkProcessed(ctx, key)
		}},
		{"successful Exec", func(ctx context.Context, i idempotence.Idempotence, key string) error {
			return i.Exec(ctx, key, func(context.Context) error { return nil })
		}},
	}

	for _, tc := range marks {
		runInBubble(t, tc.name, func(t *testing.T) {
			i := newIdempotence(t, opts...)
			ctx := context.Background()
			key := testutil.RandomString(5)
			require.NoError(t, tc.mark(ctx, i, key))

			runs := 0
			exec := func(context.Context) error {
				runs++
				return nil
			}

			// Well past the 1s claim timeout, one second before SuccessfulTTL.
			time.Sleep(successfulTTL - time.Second)
			processed, err := i.Processed(ctx, key)
			require.NoError(t, err)
			assert.True(t, processed, "the mark should last for SuccessfulTTL")
			require.NoError(t, i.Exec(ctx, key, exec))
			assert.Equal(t, 0, runs, "a redelivery within SuccessfulTTL should be skipped")

			// One second after SuccessfulTTL.
			time.Sleep(2 * time.Second)
			processed, err = i.Processed(ctx, key)
			require.NoError(t, err)
			assert.False(t, processed, "the mark should expire after SuccessfulTTL")
			require.NoError(t, i.Exec(ctx, key, exec))
			assert.Equal(t, 1, runs, "once the mark expires the key runs again")
		})
	}
}

func TestIdempotenceIsolation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		_, _, redisClient := testutil.NewSynctestRedis(t)

		// Create two idempotence instances with different deployment IDs
		i1 := idempotence.New(redisClient,
			idempotence.WithTimeout(1*time.Second),
			idempotence.WithSuccessfulTTL(24*time.Hour),
			idempotence.WithDeploymentID("dp_001"),
		)
		i2 := idempotence.New(redisClient,
			idempotence.WithTimeout(1*time.Second),
			idempotence.WithSuccessfulTTL(24*time.Hour),
			idempotence.WithDeploymentID("dp_002"),
		)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		// Use the same key for both
		sharedKey := "shared-idempotency-key"

		exec1Count := 0
		exec2Count := 0

		// Execute on instance 1
		err := i1.Exec(ctx, sharedKey, func(ctx context.Context) error {
			exec1Count++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, exec1Count)

		// Execute on instance 2 with same key - should execute (different deployment)
		err = i2.Exec(ctx, sharedKey, func(ctx context.Context) error {
			exec2Count++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, exec2Count, "Instance 2 should execute independently")

		// Execute on instance 1 again - should be idempotent
		err = i1.Exec(ctx, sharedKey, func(ctx context.Context) error {
			exec1Count++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, exec1Count, "Instance 1 should remain idempotent")

		// Execute on instance 2 again - should be idempotent
		err = i2.Exec(ctx, sharedKey, func(ctx context.Context) error {
			exec2Count++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, exec2Count, "Instance 2 should remain idempotent")
	})
}

func TestIdempotence_Failure(t *testing.T) {
	t.Parallel()

	errExec := errors.New("exec error")

	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(1 * time.Second),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
	}

	runInBubble(t, "when 2nd exec is within processing window", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec, countexec, cleanup := setupCountExec(t, ctx, 200*time.Millisecond, func() error { return errExec })
		defer cleanup()

		key := testutil.RandomString(5)
		err1chan := make(chan error, 1)
		err2chan := make(chan error, 1)
		go func() {
			err1chan <- i.Exec(ctx, key, exec) // 1st exec
		}()
		synctest.Wait() // 1st exec is running
		go func() {
			err2chan <- i.Exec(ctx, key, exec) // 2nd exec
		}()

		var err1, err2 error
		select {
		case err1 = <-err1chan:
		case <-time.After(2 * time.Second):
			require.Fail(t, "timeout waiting for err1")
		}
		select {
		case err2 = <-err2chan:
		case <-time.After(2 * time.Second):
			require.Fail(t, "timeout waiting for err2")
		}
		var count atomic.Int64
		go countexec(&count)
		synctest.Wait()
		cancel()
		assert.Equal(t, errExec, err1, "first execution should return exec error")
		assert.Equal(t, idempotence.ErrConflict, err2, "second execution should return conflict error")
		assert.EqualValues(t, 1, count.Load(), "should execute once")
	})

	runInBubble(t, "when 2nd exec is after 1st exec completion", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exec, countexec, cleanup := setupCountExec(t, ctx, 100*time.Millisecond, func() error { return errExec })
		defer cleanup()
		key := testutil.RandomString(5)
		err1 := i.Exec(ctx, key, exec) // 1st exec
		err2 := i.Exec(ctx, key, exec) // 2nd exec (after 1st completed)
		var count atomic.Int64
		go countexec(&count)
		synctest.Wait()
		cancel()
		assert.Equal(t, errExec, err1, "first execution should return exec error")
		assert.Equal(t, errExec, err2, "second execution should return exec error")
		assert.EqualValues(t, 2, count.Load(), "should execute twice")
	})
}

// A run that outlives its claim loses it to the next run. When it then fails,
// it must leave that run's claim alone, or a third run starts alongside it.
func TestIdempotence_FailureAfterClaimExpiredKeepsNextClaim(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		i := newIdempotence(t,
			idempotence.WithTimeout(5*time.Second),
			idempotence.WithSuccessfulTTL(24*time.Hour),
		)
		ctx := context.Background()
		key := testutil.RandomString(5)

		var runs atomic.Int64
		run := func(d time.Duration, err error) func(context.Context) error {
			return func(context.Context) error {
				runs.Add(1)
				time.Sleep(d)
				return err
			}
		}

		errExec := errors.New("exec error")
		err1chan := make(chan error, 1)
		err2chan := make(chan error, 1)
		go func() {
			// Claim expires at 5s, the run fails at 8s.
			err1chan <- i.Exec(ctx, key, run(8*time.Second, errExec))
		}()
		go func() {
			// Claims the expired key at 6s and holds it until 10s.
			time.Sleep(6 * time.Second)
			err2chan <- i.Exec(ctx, key, run(4*time.Second, nil))
		}()

		// 1st run has failed, 2nd run is still in flight.
		time.Sleep(9 * time.Second)
		err3 := i.Exec(ctx, key, run(0, nil))

		assert.Equal(t, errExec, <-err1chan)
		assert.NoError(t, <-err2chan)
		assert.NoError(t, err3, "should wait for the 2nd run instead of running")
		assert.EqualValues(t, 2, runs.Load(), "the 3rd exec should not run")
	})
}

// A duplicate of a run in flight returns as soon as that run resolves, not
// after the whole claim timeout: the timeout covers the slowest run.
func TestIdempotence_DuplicateReturnsWhenRunResolves(t *testing.T) {
	t.Parallel()

	const timeout = 15 * time.Second
	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(timeout),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
	}
	errExec := errors.New("exec error")

	tests := []struct {
		name    string
		execErr error
		wantErr error
	}{
		{"run succeeds", nil, nil},
		{"run fails", errExec, idempotence.ErrConflict},
	}

	for _, tc := range tests {
		runInBubble(t, tc.name, func(t *testing.T) {
			i := newIdempotence(t, opts...)
			ctx := context.Background()
			key := testutil.RandomString(5)

			var runs atomic.Int64
			exec := func(context.Context) error {
				runs.Add(1)
				time.Sleep(8 * time.Second)
				return tc.execErr
			}

			start := time.Now()
			go func() {
				i.Exec(ctx, key, exec) // 1st exec
			}()
			time.Sleep(time.Second)
			err := i.Exec(ctx, key, exec) // 2nd exec

			assert.Equal(t, tc.wantErr, err)
			assert.EqualValues(t, 1, runs.Load(), "should execute once")
			assert.Less(t, time.Since(start), 10*time.Second, "should not wait for the claim timeout")
		})
	}
}

// A duplicate waiting on a run in flight returns as soon as its context is
// done, so a shutdown does not wait for the run or for the next poll.
func TestIdempotence_DuplicateReturnsWhenContextIsDone(t *testing.T) {
	t.Parallel()

	runInBubble(t, "context canceled", func(t *testing.T) {
		i := newIdempotence(t,
			idempotence.WithTimeout(15*time.Second),
			idempotence.WithSuccessfulTTL(24*time.Hour),
		)
		key := testutil.RandomString(5)

		var runs atomic.Int64
		exec := func(context.Context) error {
			runs.Add(1)
			time.Sleep(8 * time.Second)
			return nil
		}

		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			i.Exec(context.Background(), key, exec) // 1st exec
		}()
		time.Sleep(time.Second)

		// Cancel between two polls of the key.
		const cancelAfter = 500 * time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.AfterFunc(cancelAfter, cancel)

		start := time.Now()
		err := i.Exec(ctx, key, exec) // 2nd exec

		assert.ErrorIs(t, err, context.Canceled)
		assert.EqualValues(t, 1, runs.Load(), "should execute once")
		assert.Equal(t, cancelAfter, time.Since(start), "should return when the context is done")

		<-firstDone
	})
}

// Setup:
// - 1 subscriber, 1 publisher
// - 1 message, failed twice before success
// The 2 failed execution won't ack or nack the message to test visibility timeout.
func TestIntegrationIdempotence_WithUnackedFailures(t *testing.T) {
	t.Parallel()

	visibilityTimeout := 2 * time.Second
	mq := startQueueWithVisibilityTimeout(context.Background(), t, visibilityTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), visibilityTimeout*3+time.Second)
	defer cancel()

	subscription, err := mq.Subscribe(ctx)
	require.Nil(t, err)

	msgs := []MockMsg{}
	go func() {
		defer subscription.Shutdown(ctx)
		i := idempotence.New(testutil.CreateTestRedisClient(t),
			idempotence.WithTimeout(3*time.Second),
		)

		for {
			log.Println("listening for messages...")
			msg, err := subscription.Receive(ctx)
			if err != nil {
				log.Println("subscription err", err)
				break
			}
			mockMsg := MockMsg{}
			mockMsg.FromMessage(msg)
			err = i.Exec(ctx, mockMsg.ID, func(context.Context) error {
				msgs = append(msgs, mockMsg)
				if len(msgs) < 3 {
					log.Println("exec: failed")
					return errors.New("failed") // return err so idempotency clears
				}
				log.Println("exec: success")
				return nil
			})
			if err == nil {
				log.Println("ack")
				msg.Ack()
			}
		}
	}()

	id := idgen.String()
	err = mq.Publish(ctx, &MockMsg{ID: id})

	require.Nil(t, err)

	<-ctx.Done()

	assert.Len(t, msgs, 3)
}

// Setup:
// - 2 subscriber, 1 publisher
// - message will sleep for 500ms before success
// - publisher will publish the same message twice to test idempotency
func TestIntegrationIdempotence_WithConcurrentHandlerAndSuccess(t *testing.T) {
	t.Parallel()

	visibilityTimeout := 2 * time.Second
	mq := startQueueWithVisibilityTimeout(context.Background(), t, visibilityTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second) // exec should only take ~1s
	defer cancel()

	subscription, err := mq.Subscribe(ctx)
	require.Nil(t, err)
	defer subscription.Shutdown(ctx)

	i := idempotence.New(testutil.CreateTestRedisClient(t),
		idempotence.WithTimeout(3*time.Second),
	)

	errchan := make(chan error)
	execTimestamps := []struct {
		Start time.Time
		End   time.Time
	}{}
	consumerFn := func(name string) {
		for {
			log.Printf("%s: listening for messages...", name)
			msg, err := subscription.Receive(ctx)
			if err != nil {
				log.Printf("%s: subscription err: %s", name, err)
				break
			}
			mockMsg := MockMsg{}
			mockMsg.FromMessage(msg)
			err = i.Exec(ctx, mockMsg.ID, func(context.Context) error {
				start := time.Now()
				time.Sleep(500 * time.Millisecond)
				end := time.Now()
				execTimestamps = append(execTimestamps, struct {
					Start time.Time
					End   time.Time
				}{Start: start, End: end})
				return nil
			})
			errchan <- err
			if err == nil {
				log.Printf("%s: ack", name)
				msg.Ack()
			} else {
				log.Printf("%s: nack", name)
				msg.Nack()
			}
		}
	}

	go consumerFn("1")
	go consumerFn("2")

	id := idgen.String()
	err = mq.Publish(ctx, &MockMsg{ID: id})
	require.Nil(t, err)
	err = mq.Publish(ctx, &MockMsg{ID: id})
	require.Nil(t, err)

	// Collect exactly 2 errors (one per published message)
	errs := make([]error, 0, 2)
	for i := 0; i < 2; i++ {
		select {
		case err := <-errchan:
			errs = append(errs, err)
		case <-ctx.Done():
			require.Fail(t, "timeout waiting for consumer results")
		}
	}

	assert.Len(t, execTimestamps, 1)
	require.Len(t, errs, 2, "should have 2 errors")
	assert.True(t, errs[0] == nil && errs[1] == nil, "both consumers should succeed")
}

// Setup:
// - 2 subscriber, 1 publisher
// - message will failed twice, each exec taking 500ms
// - publisher will publish the same message twice to test idempotency
func TestIntegrationIdempotence_WithConcurrentHandlerAndFailedExecution(t *testing.T) {
	t.Parallel()

	visibilityTimeout := 2 * time.Second
	mq := startQueueWithVisibilityTimeout(context.Background(), t, visibilityTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), visibilityTimeout*3+time.Second)
	defer cancel()

	subscription, err := mq.Subscribe(ctx)
	require.Nil(t, err)
	defer subscription.Shutdown(ctx)

	i := idempotence.New(testutil.CreateTestRedisClient(t),
		idempotence.WithTimeout(3*time.Second),
	)

	execTimestamps := []struct {
		Start time.Time
		End   time.Time
	}{}
	consumerFn := func(name string) {
		for {
			log.Printf("%s: listening for messages...", name)
			msg, err := subscription.Receive(ctx)
			if err != nil {
				log.Printf("%s: subscription err: %s", name, err)
				break
			}
			mockMsg := MockMsg{}
			mockMsg.FromMessage(msg)
			err = i.Exec(ctx, mockMsg.ID, func(context.Context) error {
				start := time.Now()
				time.Sleep(500 * time.Millisecond)
				end := time.Now()
				execTimestamps = append(execTimestamps, struct {
					Start time.Time
					End   time.Time
				}{Start: start, End: end})
				if len(execTimestamps) < 3 {
					log.Printf("%s: exec: failed", name)
					return errors.New("failed") // return err so idempotency clears
				}
				log.Printf("%s: exec: success", name)
				return nil
			})
			if err == nil {
				log.Printf("%s: ack", name)
				msg.Ack()
			} else {
				log.Printf("%s: nack", name)
				msg.Nack()
			}
		}
	}

	go consumerFn("1")
	go consumerFn("2")

	id := idgen.String()
	err = mq.Publish(ctx, &MockMsg{ID: id})
	require.Nil(t, err)
	err = mq.Publish(ctx, &MockMsg{ID: id})
	require.Nil(t, err)

	<-ctx.Done()

	require.Len(t, execTimestamps, 3)
	prevEnd := execTimestamps[0].End
	for i, timestamp := range execTimestamps {
		if i == 0 {
			continue
		}
		require.Less(t, prevEnd, timestamp.Start, "executions should not overlap")
	}
}

type MockMsg struct {
	ID string
}

var _ mqs.IncomingMessage = &MockMsg{}

func (m *MockMsg) FromMessage(msg *mqs.Message) error {
	m.ID = string(msg.Body)
	return nil
}

func (m *MockMsg) ToMessage() (*mqs.Message, error) {
	return &mqs.Message{Body: []byte(m.ID)}, nil
}

// startQueueWithVisibilityTimeout starts a NATS queue whose unacked messages
// come back after visibilityTimeout.
func startQueueWithVisibilityTimeout(ctx context.Context, t *testing.T, visibilityTimeout time.Duration) mqs.Queue {
	t.Cleanup(testinfra.Start(t))
	mqConfig := testinfra.NewMQNATSConfig(t)
	testinfra.SetNATSAckWait(t, mqConfig, visibilityTimeout)
	mq := mqs.NewQueue(&mqConfig)
	cleanup, err := mq.Init(ctx)
	t.Cleanup(cleanup)
	require.NoError(t, err)
	return mq
}

func TestIdempotence_PanicClearsKey(t *testing.T) {
	t.Parallel()

	opts := []func(*idempotence.IdempotenceImplOptions){
		idempotence.WithTimeout(time.Minute),
		idempotence.WithSuccessfulTTL(24 * time.Hour),
	}

	runInBubble(t, "an immediate re-run executes and the panic propagates", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		key := testutil.RandomString(5)

		assert.PanicsWithValue(t, "exec blew up", func() {
			_ = i.Exec(context.Background(), key, func(context.Context) error {
				panic("exec blew up")
			})
		})

		runs := 0
		err := i.Exec(context.Background(), key, func(context.Context) error {
			runs++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, runs, "the claim was cleared, so the redelivery ran instead of conflicting")

		processed, err := i.Processed(context.Background(), key)
		require.NoError(t, err)
		assert.True(t, processed)
	})

	runInBubble(t, "the key is cleared even when the context is canceled", func(t *testing.T) {
		i := newIdempotence(t, opts...)
		key := testutil.RandomString(5)
		ctx, cancel := context.WithCancel(context.Background())

		assert.Panics(t, func() {
			_ = i.Exec(ctx, key, func(context.Context) error {
				cancel()
				panic("exec blew up")
			})
		})

		runs := 0
		err := i.Exec(context.Background(), key, func(context.Context) error {
			runs++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, runs)
	})
}
