package mqs_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	nativepubsub "cloud.google.com/go/pubsub"
	"github.com/hookdeck/outpost/internal/consumer"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/util/testinfra"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMQMaxBytes_InMemory(t *testing.T) {
	t.Parallel()
	config := mqs.QueueConfig{InMemory: &mqs.InMemoryConfig{Name: testutil.RandomString(5)}}
	testMQMaxBytes(t, config, maxBytesCase{})
}

func TestIntegrationMQMaxBytes_RabbitMQ(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	testMQMaxBytes(t, testinfra.NewMQRabbitMQConfig(t), maxBytesCase{rejectable: true})
}

func TestIntegrationMQMaxBytes_NATS(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	testMQMaxBytes(t, testinfra.NewMQNATSConfig(t), maxBytesCase{})
}

func TestIntegrationMQMaxBytes_AWSSQS(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	testMQMaxBytes(t, testinfra.NewMQAWSConfig(t, nil), maxBytesCase{})
}

func TestIntegrationMQMaxBytes_GCPPubSub(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	testMQMaxBytes(t, testinfra.NewMQGCPConfig(t, nil), maxBytesCase{})
}

// Without a limit the StreamingPull settings are the ones used before the
// option existed. With a limit the subscription drives its own stream.
func TestGCPPubSubQueue_MaxBytesLeavesStreamSettings(t *testing.T) {
	t.Parallel()
	queue := mqs.NewQueue(&mqs.QueueConfig{
		GCPPubSub:         &mqs.GCPPubSubConfig{},
		VisibilityTimeout: 30 * time.Second,
	})

	want := nativepubsub.ReceiveSettings{
		MaxOutstandingMessages: 5,
		NumGoroutines:          1,
		MaxExtension:           -1 * time.Second,
		MinExtensionPeriod:     30 * time.Second,
	}
	assert.Equal(t, want, mqs.GCPReceiveSettings(queue, mqs.WithConcurrency(5)))
	assert.Equal(t, want, mqs.GCPReceiveSettings(queue, mqs.WithConcurrency(5), mqs.WithMaxBytes(0)))
}

// Only a limit switches to the byte-limited subscription, and the subscription
// manages its own concurrency either way.
func TestIntegrationMQMaxBytes_GCPPubSubReceivePath(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	config := testinfra.NewMQGCPConfig(t, nil)
	ctx := context.Background()
	queue := mqs.NewQueue(&config)

	cases := []struct {
		name    string
		opts    []mqs.SubscribeOption
		limited bool
	}{
		{name: "no option", opts: []mqs.SubscribeOption{mqs.WithConcurrency(5)}},
		{name: "zero", opts: []mqs.SubscribeOption{mqs.WithConcurrency(5), mqs.WithMaxBytes(0)}},
		{name: "limit", opts: []mqs.SubscribeOption{mqs.WithConcurrency(5), mqs.WithMaxBytes(1 << 20)}, limited: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subscription, err := queue.Subscribe(ctx, tc.opts...)
			require.NoError(t, err)
			defer subscription.Shutdown(ctx)

			assert.Equal(t, tc.limited, mqs.IsGCPStream(subscription))
			concurrent, ok := subscription.(mqs.ConcurrentSubscription)
			require.True(t, ok)
			assert.True(t, concurrent.SupportsConcurrency())
		})
	}
}

// Messages the process has received and no handler has taken go back when the
// subscription shuts down, and another subscriber gets them at once (the
// subscription's ack deadline is 20s).
func TestIntegrationMQMaxBytes_GCPPubSubShutdownReturnsReceived(t *testing.T) {
	t.Parallel()
	t.Cleanup(testinfra.Start(t))
	config := testinfra.NewMQGCPConfig(t, nil)
	ctx := context.Background()
	queue := mqs.NewQueue(&config)
	cleanup, err := queue.Init(ctx)
	require.NoError(t, err)
	defer cleanup()

	const total = 3
	for i := range total {
		require.NoError(t, queue.Publish(ctx, &Msg{ID: fmt.Sprintf("m-%d", i)}))
	}
	subscription, err := queue.Subscribe(ctx, mqs.WithConcurrency(5), mqs.WithMaxBytes(1<<20))
	require.NoError(t, err)
	msg, err := subscription.Receive(ctx)
	require.NoError(t, err)
	msg.Ack()
	time.Sleep(time.Second)

	stopping := time.Now()
	require.NoError(t, subscription.Shutdown(ctx))
	assert.Less(t, time.Since(stopping), 2*time.Second)

	otherCtx, otherCancel := context.WithTimeout(ctx, 3*time.Second)
	defer otherCancel()
	other, err := queue.Subscribe(otherCtx, mqs.WithConcurrency(5), mqs.WithMaxBytes(1<<20))
	require.NoError(t, err)
	defer other.Shutdown(ctx)
	for i := range total - 1 {
		msg, err := other.Receive(otherCtx)
		require.NoError(t, err, "message %d was not returned to the subscription", i)
		msg.Ack()
	}
}

// maxBytesTracker records what the handlers hold. A handler joins after the
// consumer received its message and leaves before it settles, so it never
// holds more than the consumer counts.
type maxBytesTracker struct {
	mu       sync.Mutex
	bytes    int
	count    int
	maxBytes int
	maxCount int

	fullAt int
	full   chan struct{} // closed once fullAt messages are held at once
}

func (tr *maxBytesTracker) start(size int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.bytes += size
	tr.count++
	tr.maxBytes = max(tr.maxBytes, tr.bytes)
	tr.maxCount = max(tr.maxCount, tr.count)
	if tr.count == tr.fullAt {
		select {
		case <-tr.full:
		default:
			close(tr.full)
		}
	}
}

func (tr *maxBytesTracker) finish(size int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.bytes -= size
	tr.count--
}

type maxBytesCase struct {
	rejectable bool
}

// testMQMaxBytes consumes a backlog with a consumer limited to 3.5 messages
// and a count limit that never binds.
//
// It starts with small messages only, and their handlers hold them until
// four are held at once: the consumer receives while it holds less than the
// limit, so exactly that many. The rest is published then, including one
// message larger than the whole limit, and handlers become slow instead. One
// message is nacked on its first delivery.
func testMQMaxBytes(t *testing.T, config mqs.QueueConfig, tc maxBytesCase) {
	const (
		smallCount  = 12
		fitting     = 4
		handlerTime = 200 * time.Millisecond
		nackedID    = "small-00"
	)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	queue := mqs.NewQueue(&config)
	cleanup, err := queue.Init(ctx)
	require.NoError(t, err)
	defer cleanup()

	newMsg := func(id string, padding int) *Msg {
		return &Msg{ID: id, Data: map[string]string{"pad": strings.Repeat("x", padding)}}
	}
	bodySize := func(msg *Msg) int {
		m, err := msg.ToMessage()
		require.NoError(t, err)
		return len(m.Body)
	}

	var first, rest []*Msg
	for i := range smallCount {
		msg := newMsg(fmt.Sprintf("small-%02d", i), 4096)
		if i < smallCount/2 {
			first = append(first, msg)
		} else {
			rest = append(rest, msg)
		}
	}
	oversized := newMsg("oversized", 5*4096)
	rest = append([]*Msg{oversized}, rest...)
	total := len(first) + len(rest)

	limit := bodySize(first[0]) * 7 / 2
	require.Greater(t, bodySize(oversized), limit)

	subscription, err := queue.Subscribe(ctx, mqs.WithConcurrency(total), mqs.WithMaxBytes(int64(limit)))
	require.NoError(t, err)

	for _, msg := range first {
		require.NoError(t, queue.Publish(ctx, msg))
	}

	tracker := &maxBytesTracker{fullAt: fitting, full: make(chan struct{})}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-tracker.full:
		case <-ctx.Done():
			return
		}
		for _, msg := range rest {
			if !assert.NoError(t, queue.Publish(ctx, msg)) {
				stop()
				return
			}
		}
	}()

	var (
		mu     sync.Mutex
		acked  = map[string]int{}
		nacked bool
	)
	handler := handlerFunc(func(_ context.Context, msg *mqs.Message) error {
		assert.Equal(t, tc.rejectable, msg.Rejectable())
		size := len(msg.Body)
		tracker.start(size)
		select {
		case <-tracker.full:
		case <-ctx.Done():
		}
		time.Sleep(handlerTime)

		parsed := &Msg{}
		if err := parsed.FromMessage(msg); err != nil {
			tracker.finish(size)
			msg.Nack()
			return err
		}

		mu.Lock()
		nack := parsed.ID == nackedID && !nacked
		if nack {
			nacked = true
		} else {
			acked[parsed.ID]++
			if len(acked) == total {
				stop()
			}
		}
		mu.Unlock()

		tracker.finish(size)
		if nack {
			msg.Nack()
			return nil
		}
		msg.Ack()
		return nil
	})
	err = consumer.New(subscription, handler,
		consumer.WithConcurrency(total),
		consumer.WithMaxBytes(int64(limit)),
	).Run(runCtx)
	wg.Wait()

	require.NoError(t, ctx.Err(), "timed out with %d of %d messages processed, at most %d held at once", len(acked), total, tracker.maxCount)
	require.ErrorIs(t, err, context.Canceled)
	for _, msg := range append(first, rest...) {
		assert.GreaterOrEqual(t, acked[msg.ID], 1, "message %s not processed", msg.ID)
	}
	assert.True(t, nacked)
	assert.Less(t, tracker.maxBytes, limit+bodySize(oversized), "more than the limit plus one message was held")
	assert.Equal(t, fitting, tracker.maxCount, "the consumer should receive until it holds the limit, and no more")
}
