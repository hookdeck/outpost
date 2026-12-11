package consumer_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hookdeck/outpost/internal/consumer"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// byteBacklog is a subscription with a fixed backlog. It tracks the body
// bytes received and not yet settled.
type byteBacklog struct {
	budget int

	mu         sync.Mutex
	msgs       []*backlogMessage
	next       int
	held       int
	peak       int
	overBudget int // receives made while held was at or over budget
}

type backlogMessage struct {
	backlog              *byteBacklog
	size                 int
	rejectable           bool
	acks, nacks, rejects atomic.Int32
}

func (m *backlogMessage) settle() {
	m.backlog.mu.Lock()
	defer m.backlog.mu.Unlock()
	m.backlog.held -= m.size
}

func (m *backlogMessage) Ack()  { m.acks.Add(1); m.settle() }
func (m *backlogMessage) Nack() { m.nacks.Add(1); m.settle() }

type rejectableBacklogMessage struct{ *backlogMessage }

func (m rejectableBacklogMessage) Reject() { m.rejects.Add(1); m.settle() }

func newByteBacklog(budget int, sizes ...int) *byteBacklog {
	b := &byteBacklog{budget: budget}
	for _, size := range sizes {
		b.msgs = append(b.msgs, &backlogMessage{backlog: b, size: size})
	}
	return b
}

func (b *byteBacklog) Receive(ctx context.Context) (*mqs.Message, error) {
	b.mu.Lock()
	if b.next == len(b.msgs) {
		b.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer b.mu.Unlock()
	m := b.msgs[b.next]
	b.next++
	if b.budget > 0 && b.held >= b.budget {
		b.overBudget++
	}
	b.held += m.size
	b.peak = max(b.peak, b.held)
	msg := &mqs.Message{QueueMessage: m, Body: make([]byte, m.size)}
	if m.rejectable {
		msg.QueueMessage = rejectableBacklogMessage{m}
	}
	return msg, nil
}

func (b *byteBacklog) Shutdown(context.Context) error { return nil }

func (b *byteBacklog) received() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.next
}

type concurrentBacklog struct{ *byteBacklog }

func (concurrentBacklog) SupportsConcurrency() bool { return true }

// forBothLoops runs test against the semaphore loop and the loop used for
// subscriptions that manage their own concurrency, each in a synctest bubble.
// run starts a consumer on the backlog and returns its result channel.
func forBothLoops(t *testing.T, test func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error)) {
	t.Parallel()
	for _, mode := range []struct {
		name       string
		concurrent bool
	}{
		{"semaphore", false},
		{"concurrent", true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				test(t, func(ctx context.Context, b *byteBacklog, h consumer.MessageHandler, opts ...consumer.Option) <-chan error {
					var sub mqs.Subscription = b
					if mode.concurrent {
						sub = concurrentBacklog{b}
					}
					done := make(chan error, 1)
					go func() { done <- consumer.New(sub, h, opts...).Run(ctx) }()
					return done
				})
			})
		})
	}
}

// lateSettle is a handler that returns without settling, like the log queue's:
// the messages are settled later through the returned channel.
func lateSettle() (*handlerImpl, chan *mqs.Message) {
	msgs := make(chan *mqs.Message, 64)
	return &handlerImpl{handle: func(_ context.Context, msg *mqs.Message) error {
		msgs <- msg
		return nil
	}}, msgs
}

func TestConsumer_MaxBytesBacklogStaysWithinBudgetPlusOneMessage(t *testing.T) {
	forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		const budget, largest = 100, 250
		sizes := []int{30, 50, 10, largest, 5, 5, 60, 40, 120, 1, 99, 1, 1, 100, 70, 30, 2, 150, 20, 80}
		backlog := newByteBacklog(budget, sizes...)

		var handled atomic.Int32
		handler := &handlerImpl{handle: func(_ context.Context, msg *mqs.Message) error {
			time.Sleep(time.Duration(len(msg.Body)) * time.Millisecond)
			if handled.Add(1)%3 == 0 {
				msg.Nack()
			} else {
				msg.Ack()
			}
			return nil
		}}
		done := run(ctx, backlog, handler, consumer.WithConcurrency(4), consumer.WithMaxBytes(budget))

		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(len(sizes)), handled.Load())
		assert.Zero(t, backlog.overBudget, "received while the budget was full")
		assert.Less(t, backlog.peak, budget+largest)
		assert.Greater(t, backlog.peak, budget, "the backlog should fill the budget")
		assert.Zero(t, backlog.held)

		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestConsumer_MaxBytesOversizedMessageHoldsTheBudgetAlone(t *testing.T) {
	forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		backlog := newByteBacklog(10, 50, 1, 1)
		handler, msgs := lateSettle()
		done := run(ctx, backlog, handler, consumer.WithConcurrency(3), consumer.WithMaxBytes(10))

		synctest.Wait()
		require.Equal(t, 1, backlog.received(), "nothing is received while the oversized message is held")

		(<-msgs).Ack()
		synctest.Wait()
		assert.Equal(t, 3, backlog.received())

		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestConsumer_MaxBytesReleasedWhenSettled(t *testing.T) {
	errHandler := errors.New("handler failed")
	cases := []struct {
		name                 string
		rejectable           bool
		handle               func(*mqs.Message) error
		acks, nacks, rejects int32
	}{
		{name: "ack", handle: func(m *mqs.Message) error { m.Ack(); return nil }, acks: 1},
		{name: "nack", handle: func(m *mqs.Message) error { m.Nack(); return nil }, nacks: 1},
		{name: "nack and error", handle: func(m *mqs.Message) error { m.Nack(); return errHandler }, nacks: 1},
		{name: "reject", rejectable: true, handle: func(m *mqs.Message) error { m.Reject(); return nil }, rejects: 1},
		{name: "reject without broker support", handle: func(m *mqs.Message) error { m.Reject(); return nil }, nacks: 1},
		{name: "error, not settled", handle: func(m *mqs.Message) error { return errHandler }},
		{name: "panic, not settled", handle: func(m *mqs.Message) error { panic("handler blew up") }, nacks: 1},
		{name: "ack then panic", handle: func(m *mqs.Message) error { m.Ack(); panic("handler blew up") }, acks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
				ctx, cancel := context.WithCancel(t.Context())
				backlog := newByteBacklog(1, 1, 1)
				first := backlog.msgs[0]
				first.rejectable = tc.rejectable

				second := make(chan struct{})
				var n atomic.Int32
				h := &handlerImpl{handle: func(_ context.Context, msg *mqs.Message) error {
					if n.Add(1) == 1 {
						assert.Equal(t, tc.rejectable, msg.Rejectable())
						return tc.handle(msg)
					}
					close(second)
					return nil
				}}
				done := run(ctx, backlog, h, consumer.WithConcurrency(2), consumer.WithMaxBytes(1))

				synctest.Wait()
				select {
				case <-second:
				default:
					t.Fatal("the second message was not received: the first one's bytes were not released")
				}
				assert.Equal(t, tc.acks, first.acks.Load(), "acks")
				assert.Equal(t, tc.nacks, first.nacks.Load(), "nacks")
				assert.Equal(t, tc.rejects, first.rejects.Load(), "rejects")

				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

func TestConsumer_MaxBytesReleasedOncePerMessage(t *testing.T) {
	forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		backlog := newByteBacklog(2, 2, 2, 2)

		msgs := make(chan *mqs.Message, 3)
		handler := &handlerImpl{handle: func(_ context.Context, msg *mqs.Message) error {
			msgs <- msg
			if len(msgs) == 1 {
				return errors.New("handler failed")
			}
			return nil
		}}
		done := run(ctx, backlog, handler, consumer.WithConcurrency(3), consumer.WithMaxBytes(2))

		synctest.Wait()
		require.Equal(t, 2, backlog.received(), "the failed message's bytes are released, the second one's are held")

		failed := <-msgs
		failed.Ack()
		failed.Nack()
		synctest.Wait()
		assert.Equal(t, 2, backlog.received(), "settling a released message must not release again")
		assert.Equal(t, int32(1), backlog.msgs[0].acks.Load())
		assert.Equal(t, int32(0), backlog.msgs[0].nacks.Load())

		(<-msgs).Ack()
		synctest.Wait()
		assert.Equal(t, 3, backlog.received())

		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestConsumer_MaxBytesHeldUntilLateSettle(t *testing.T) {
	forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		backlog := newByteBacklog(2, 1, 1, 1, 1, 1)
		handler, msgs := lateSettle()
		done := run(ctx, backlog, handler, consumer.WithConcurrency(1), consumer.WithMaxBytes(2))

		synctest.Wait()
		require.Equal(t, 2, backlog.received(), "bytes stay counted after the handler returned")

		(<-msgs).Ack()
		synctest.Wait()
		assert.Equal(t, 3, backlog.received())

		(<-msgs).Nack()
		synctest.Wait()
		assert.Equal(t, 4, backlog.received())

		cancel()
		assert.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestConsumer_MaxBytesOffLeavesMessagesUnwrapped(t *testing.T) {
	for name, opts := range map[string][]consumer.Option{"unset": nil, "zero": {consumer.WithMaxBytes(0)}} {
		t.Run(name, func(t *testing.T) {
			forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
				ctx, cancel := context.WithCancel(t.Context())
				backlog := newByteBacklog(0, 100, 100, 100, 100, 100)
				handler, msgs := lateSettle()
				done := run(ctx, backlog, handler, append(opts, consumer.WithConcurrency(1))...)

				synctest.Wait()
				require.Equal(t, 5, backlog.received())
				for range 5 {
					assert.Contains(t, backlog.msgs, (<-msgs).QueueMessage)
				}

				cancel()
				assert.ErrorIs(t, <-done, context.Canceled)
			})
		})
	}
}

func TestConsumer_MaxBytesShutdownWithFullBudget(t *testing.T) {
	forBothLoops(t, func(t *testing.T, run func(context.Context, *byteBacklog, consumer.MessageHandler, ...consumer.Option) <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		backlog := newByteBacklog(1, 1, 1)
		handler, _ := lateSettle()
		done := run(ctx, backlog, handler, consumer.WithConcurrency(2), consumer.WithMaxBytes(1))

		synctest.Wait()
		require.Equal(t, 1, backlog.received())

		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		default:
			t.Fatal("the consumer did not stop while the budget was full")
		}
		assert.Equal(t, 1, backlog.received())
		assert.Zero(t, backlog.msgs[0].acks.Load()+backlog.msgs[0].nacks.Load(), "the held message is left to its owner")
	})
}

func TestConsumer_MaxBytesAboveTrafficLeavesCountLimitInCharge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		backlog := newByteBacklog(1<<30, 100, 100, 100, 100, 100)
		proceed := make(chan struct{})
		handler := &handlerImpl{handle: func(_ context.Context, msg *mqs.Message) error {
			<-proceed
			msg.Ack()
			return nil
		}}
		done := make(chan error, 1)
		go func() {
			done <- consumer.New(backlog, handler, consumer.WithConcurrency(2), consumer.WithMaxBytes(1<<30)).Run(ctx)
		}()

		synctest.Wait()
		assert.Equal(t, 2, backlog.received())
		proceed <- struct{}{}
		synctest.Wait()
		assert.Equal(t, 3, backlog.received())

		cancel()
		close(proceed)
		<-done
	})
}
