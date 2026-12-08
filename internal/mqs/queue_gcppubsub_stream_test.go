package mqs_test

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cloud.google.com/go/pubsub/apiv1/pubsubpb"
	"github.com/hookdeck/outpost/internal/batcher"
	"github.com/hookdeck/outpost/internal/consumer"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const fakeStreamVisibilityTimeout = 30 * time.Second

type fakeModAck struct {
	ackIDs  []string
	seconds int32
	at      time.Time
}

// fakeStreamServer is an in-memory Pub/Sub subscriber service. A stream gets
// messages while its unacknowledged ones are under max_outstanding_messages
// (exact) and max_outstanding_bytes (counted at size/compression), and while
// less than pipeBytes are sent and not read. After a half-close it sends
// nothing more; the client reads what was sent, then EOF.
type fakeStreamServer struct {
	mu          sync.Mutex
	changed     chan struct{}
	backlog     []*pubsubpb.ReceivedMessage
	streams     []*fakeStream
	owner       map[string]*fakeStream
	sizes       map[string]int64
	pipeBytes   int64
	perResponse int
	compression int64
	failNext    []error
	acked       []string
	nacked      []string
	modAcks     []fakeModAck
	closed      bool

	ignoreHalfClose bool
	blockOpen       bool
	openDelay       time.Duration
	// beforeRecv runs when the client asks for the next response, i.e. after
	// it has taken in the previous one.
	beforeRecv func()

	unsettled     int64 // sent to a stream and not acked or nacked
	peakUnsettled int64
}

var _ mqs.GCPStreamClient = &fakeStreamServer{}

func newFakeStreamServer() *fakeStreamServer {
	return &fakeStreamServer{
		changed:     make(chan struct{}),
		owner:       map[string]*fakeStream{},
		sizes:       map[string]int64{},
		perResponse: 1,
		compression: 1,
	}
}

type fakeStream struct {
	srv         *fakeStreamServer
	ctx         context.Context
	openedAt    time.Time
	initial     *pubsubpb.StreamingPullRequest
	keepAlives  []time.Time
	pipe        []*pubsubpb.StreamingPullResponse
	pipeBytes   int64
	outstanding int64
	counted     int64
	halfClosed  bool
	ended       bool
	endedAt     time.Time
	fail        error
}

func (f *fakeStreamServer) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeStreamServer) publish(msgs ...*pubsubpb.ReceivedMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.backlog = append(f.backlog, msgs...)
	f.pumpLocked()
}

func (f *fakeStreamServer) pumpLocked() {
	for _, st := range f.streams {
		if st.initial == nil || st.halfClosed || st.ended || st.fail != nil || st.ctx.Err() != nil {
			continue
		}
		for len(f.backlog) > 0 {
			if f.pipeBytes > 0 && st.pipeBytes >= f.pipeBytes {
				break
			}
			var out []*pubsubpb.ReceivedMessage
			var bytes int64
			for len(f.backlog) > 0 && len(out) < f.perResponse &&
				st.outstanding < st.initial.MaxOutstandingMessages &&
				(st.counted < st.initial.MaxOutstandingBytes || st.initial.MaxOutstandingBytes == 0) {
				m := f.backlog[0]
				f.backlog = f.backlog[1:]
				size := int64(len(m.Message.Data))
				out = append(out, m)
				bytes += size
				st.outstanding++
				st.counted += size / f.compression
				f.owner[m.AckId] = st
				f.sizes[m.AckId] = size
			}
			if len(out) == 0 {
				break
			}
			st.pipe = append(st.pipe, &pubsubpb.StreamingPullResponse{ReceivedMessages: out})
			st.pipeBytes += bytes
			f.unsettled += bytes
			f.peakUnsettled = max(f.peakUnsettled, f.unsettled)
		}
	}
	f.notifyLocked()
}

// endStreams ends every open stream with err, as Pub/Sub does on its own.
func (f *fakeStreamServer) endStreams(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.streams {
		if !st.ended {
			st.fail = err
		}
	}
	f.notifyLocked()
}

func (f *fakeStreamServer) StreamingPull(ctx context.Context) (mqs.GCPStream, error) {
	f.mu.Lock()
	block, delay := f.blockOpen, f.openDelay
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	st := &fakeStream{srv: f, ctx: ctx, openedAt: time.Now()}
	if len(f.failNext) > 0 {
		st.fail = f.failNext[0]
		f.failNext = f.failNext[1:]
	}
	f.streams = append(f.streams, st)
	return st, nil
}

func (st *fakeStream) Send(req *pubsubpb.StreamingPullRequest) error {
	f := st.srv
	f.mu.Lock()
	defer f.mu.Unlock()
	if st.initial == nil {
		st.initial = req
		f.pumpLocked()
		return nil
	}
	st.keepAlives = append(st.keepAlives, time.Now())
	return nil
}

func (st *fakeStream) CloseSend() error {
	f := st.srv
	f.mu.Lock()
	defer f.mu.Unlock()
	st.halfClosed = !f.ignoreHalfClose
	f.notifyLocked()
	return nil
}

func (st *fakeStream) Recv() (*pubsubpb.StreamingPullResponse, error) {
	f := st.srv
	f.mu.Lock()
	beforeRecv := f.beforeRecv
	f.mu.Unlock()
	if beforeRecv != nil {
		beforeRecv()
	}
	for {
		f.mu.Lock()
		if st.fail != nil {
			st.end()
			f.mu.Unlock()
			return nil, st.fail
		}
		if len(st.pipe) > 0 {
			res := st.pipe[0]
			st.pipe = st.pipe[1:]
			for _, m := range res.ReceivedMessages {
				st.pipeBytes -= int64(len(m.Message.Data))
			}
			f.pumpLocked()
			f.mu.Unlock()
			return res, nil
		}
		if st.halfClosed {
			st.end()
			f.mu.Unlock()
			return nil, io.EOF
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-changed:
		case <-st.ctx.Done():
			f.mu.Lock()
			st.end()
			f.mu.Unlock()
			return nil, status.FromContextError(st.ctx.Err()).Err()
		}
	}
}

func (st *fakeStream) end() {
	if !st.ended {
		st.ended = true
		st.endedAt = time.Now()
	}
}

func (f *fakeStreamServer) settleLocked(ackIDs []string) {
	for _, id := range ackIDs {
		if st, ok := f.owner[id]; ok {
			st.outstanding--
			st.counted -= f.sizes[id] / f.compression
			f.unsettled -= f.sizes[id]
			delete(f.owner, id)
		}
	}
	f.pumpLocked()
}

func (f *fakeStreamServer) Acknowledge(_ context.Context, req *pubsubpb.AcknowledgeRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acked = append(f.acked, req.AckIds...)
	f.settleLocked(req.AckIds)
	return nil
}

func (f *fakeStreamServer) ModifyAckDeadline(_ context.Context, req *pubsubpb.ModifyAckDeadlineRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.AckDeadlineSeconds == 0 {
		f.nacked = append(f.nacked, req.AckIds...)
		f.settleLocked(req.AckIds)
		return nil
	}
	f.modAcks = append(f.modAcks, fakeModAck{ackIDs: req.AckIds, seconds: req.AckDeadlineSeconds, at: time.Now()})
	return nil
}

func (f *fakeStreamServer) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

type fakeStreamInfo struct {
	maxMessages int64
	maxBytes    int64
	deadline    int32
	keepAlives  int
	open        bool
	halfClosed  bool
	openedAt    time.Time
	endedAt     time.Time
}

type fakeStreamState struct {
	streams []fakeStreamInfo
	open    int
	// openMessages is the sum of the open streams' message limits.
	openMessages int64
	acked        []string
	nacked       []string
	modAcks      []fakeModAck
	backlog      int
	peak         int64
	closed       bool
}

func (f *fakeStreamServer) state() fakeStreamState {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := fakeStreamState{
		acked:   append([]string(nil), f.acked...),
		nacked:  append([]string(nil), f.nacked...),
		modAcks: append([]fakeModAck(nil), f.modAcks...),
		backlog: len(f.backlog),
		peak:    f.peakUnsettled,
		closed:  f.closed,
	}
	for _, st := range f.streams {
		info := fakeStreamInfo{keepAlives: len(st.keepAlives), open: !st.ended && st.ctx.Err() == nil, halfClosed: st.halfClosed, openedAt: st.openedAt, endedAt: st.endedAt}
		if st.initial != nil {
			info.maxMessages, info.maxBytes, info.deadline = st.initial.MaxOutstandingMessages, st.initial.MaxOutstandingBytes, st.initial.StreamAckDeadlineSeconds
		}
		if info.open {
			out.open++
			out.openMessages += info.maxMessages
		}
		out.streams = append(out.streams, info)
	}
	return out
}

func fakeStreamMessages(first, n int, data []byte) []*pubsubpb.ReceivedMessage {
	msgs := make([]*pubsubpb.ReceivedMessage, n)
	for i := range msgs {
		msgs[i] = &pubsubpb.ReceivedMessage{
			AckId:   fmt.Sprintf("ack-%d", first+i),
			Message: &pubsubpb.PubsubMessage{MessageId: fmt.Sprintf("m-%d", first+i), Data: data},
		}
	}
	return msgs
}

func streamSubscribe(ctx context.Context, server *fakeStreamServer, concurrency int, maxBytes int64) mqs.Subscription {
	return mqs.GCPStreamSubscribe(ctx, server, fakeStreamVisibilityTimeout, mqs.WithConcurrency(concurrency), mqs.WithMaxBytes(maxBytes))
}

func receiveN(t *testing.T, ctx context.Context, sub mqs.Subscription, n int) []*mqs.Message {
	t.Helper()
	msgs := make([]*mqs.Message, n)
	for i := range msgs {
		msg, err := sub.Receive(ctx)
		require.NoError(t, err)
		msgs[i] = msg
	}
	return msgs
}

func TestGCPPubSubStream_OpensWithTheMessageLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 5, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 2, 1<<20)
		defer sub.Shutdown(ctx)

		msgs := receiveN(t, ctx, sub, 2)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 1)
		assert.EqualValues(t, 2, st.streams[0].maxMessages)
		assert.EqualValues(t, 1<<20, st.streams[0].maxBytes)
		assert.EqualValues(t, fakeStreamVisibilityTimeout/time.Second, st.streams[0].deadline)
		assert.Equal(t, 3, st.backlog, "the message limit is the stream's")
		var extended []string
		for _, m := range st.modAcks {
			assert.EqualValues(t, fakeStreamVisibilityTimeout/time.Second, m.seconds)
			extended = append(extended, m.ackIDs...)
		}
		assert.ElementsMatch(t, []string{"ack-0", "ack-1"}, extended, "each message gets the visibility timeout when it is read")

		msgs[0].Ack()
		msgs[1].Nack()
		rest := receiveN(t, ctx, sub, 2)
		for _, msg := range rest {
			msg.Ack()
		}
		synctest.Wait()
		st = server.state()
		assert.Contains(t, st.acked, "ack-0")
		assert.Equal(t, []string{"ack-1"}, st.nacked)
		assert.Len(t, st.streams, 1, "settling does not reopen the stream")

		time.Sleep(2*mqs.GCPStreamKeepAlive + time.Second)
		assert.Equal(t, 2, server.state().streams[0].keepAlives)
	})
}

// A response that takes the subscription to the byte limit closes the
// stream. What Pub/Sub had already sent is read and handed over, and no
// stream is open until most of it is settled.
func TestGCPPubSubStream_ClosesAtTheLimitAndKeepsWhatWasSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			limit = 1 << 20
			size  = 16 << 10
		)
		ctx := context.Background()
		server := newFakeStreamServer()
		server.perResponse = 70
		server.pipeBytes = 2 << 20
		server.compression = 1000
		server.publish(fakeStreamMessages(0, 1000, make([]byte, size))...)
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 1)
		assert.True(t, st.streams[0].halfClosed)
		assert.False(t, st.streams[0].open)
		sent := 1000 - st.backlog
		assert.Equal(t, 210, sent, "the first response reaches the limit; two more were already sent")
		unsettled, _ := mqs.GCPStreamUnsettled(sub)
		require.Equal(t, sent, unsettled, "the responses read after the close were not kept")

		time.Sleep(5 * time.Minute)
		assert.Len(t, server.state().streams, 1, "a stream was opened while the limit was full")
		assert.Empty(t, server.state().nacked)

		msgs := receiveN(t, ctx, sub, sent)
		synctest.Wait()
		assert.Len(t, server.state().streams, 1)

		// A stream opens once half the messages that fit under the limit (63)
		// fit beside what is unsettled.
		for _, msg := range msgs[:sent-32] {
			msg.Ack()
		}
		synctest.Wait()
		assert.Len(t, server.state().streams, 1, "reopened with more than half the limit unsettled")
		msgs[sent-32].Ack()
		synctest.Wait()
		st = server.state()
		require.Len(t, st.streams, 2)
		assert.EqualValues(t, 32, st.streams[1].maxMessages, "the new stream takes what stays under the limit")
		assert.EqualValues(t, limit, st.streams[1].maxBytes)
		assert.True(t, st.streams[1].open)
	})
}

// Streams whose message limits do not fit the size of the messages they have
// been carrying for a second are closed before the byte limit is reached. The
// next ones ask for what fits, and the count is back at what fits under the
// limit once the earlier messages are settled.
func TestGCPPubSubStream_RefitsWhenMessagesAreTooLargeForTheCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			limit = 64 << 20
			size  = 5 << 20
		)
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		server.publish(fakeStreamMessages(0, 3, make([]byte, size))...)
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		// The sizes are checked every 250 ms and have to be too large at each
		// check for a second.
		msgs := receiveN(t, ctx, sub, 3)
		time.Sleep(mqs.GCPStreamCheckEvery + mqs.GCPStreamResizeAfter - time.Millisecond)
		synctest.Wait()
		require.True(t, server.state().streams[0].open)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		st := server.state()
		assert.False(t, st.streams[0].open)
		require.Len(t, st.streams, 2)
		assert.EqualValues(t, 9, st.streams[1].maxMessages, "(64 - 15) MiB / 5 MiB")

		for _, msg := range msgs {
			msg.Ack()
		}
		time.Sleep(mqs.GCPStreamResizeAfter - time.Millisecond)
		synctest.Wait()
		assert.Len(t, server.state().streams, 2, "the count was raised before it had been short for a second")
		time.Sleep(time.Millisecond)
		synctest.Wait()
		st = server.state()
		assert.EqualValues(t, 12, st.openMessages, "64 MiB / 5 MiB once the earlier messages are settled")
		assert.Len(t, st.streams, 3)

		// The fitted streams stay open: 12 messages are under the limit.
		server.publish(fakeStreamMessages(3, 20, make([]byte, size))...)
		rest := receiveN(t, ctx, sub, 12)
		time.Sleep(time.Minute)
		st = server.state()
		assert.Len(t, st.streams, 3)
		assert.EqualValues(t, 12, st.openMessages)
		assert.Equal(t, 8, st.backlog)
		assert.Empty(t, st.nacked)
		for _, msg := range rest {
			msg.Ack()
		}
	})
}

// Large messages now and then among small ones do not close the stream,
// whatever the rate.
func TestGCPPubSubStream_KeepsTheStreamForOccasionalLargeMessages(t *testing.T) {
	for _, every := range []time.Duration{time.Millisecond, 100 * time.Millisecond, 2 * time.Second} {
		t.Run(every.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				server := newFakeStreamServer()
				server.compression = 1000
				sub := streamSubscribe(ctx, server, 1100, 64<<20)
				defer sub.Shutdown(ctx)

				for i := range 200 {
					size := 6 << 10
					if i%20 == 0 {
						size = 5 << 20
					}
					server.publish(fakeStreamMessages(i, 1, make([]byte, size))...)
					receiveN(t, ctx, sub, 1)[0].Ack()
					time.Sleep(every)
				}
				time.Sleep(time.Minute)
				st := server.state()
				require.Len(t, st.streams, 1)
				assert.True(t, st.streams[0].open)
			})
		})
	}
}

// A steady share of large messages that a full count of would not fit closes
// the stream even though the byte limit is not reached.
func TestGCPPubSubStream_RefitsForASteadyShareOfLargeMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		sub := streamSubscribe(ctx, server, 1100, 64<<20)
		defer sub.Shutdown(ctx)

		start := time.Now()
		for i := range 1000 {
			size := 6 << 10
			if i%5 == 0 {
				size = 5 << 20
			}
			server.publish(fakeStreamMessages(i, 1, make([]byte, size))...)
			receiveN(t, ctx, sub, 1)[0].Ack()
			time.Sleep(2 * time.Millisecond)
		}
		st := server.state()
		require.GreaterOrEqual(t, len(st.streams), 2)
		assert.Equal(t, mqs.GCPStreamCheckEvery+mqs.GCPStreamResizeAfter, st.streams[0].endedAt.Sub(start))
		assert.Less(t, st.streams[1].maxMessages, int64(80), "64 MiB / mean of the last 16, three or four of them large")
		assert.Len(t, st.streams, 2)
	})
}

// After a close at the limit a stream opens once half the count that fits is
// free. The rest follows as the messages read before the close are settled,
// and the count ends at what fits under the limit.
func TestGCPPubSubStream_RecoversTheCountAsMessagesSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			limit = 64 << 20
			size  = 5 << 20
		)
		ctx := context.Background()
		server := newFakeStreamServer()
		server.pipeBytes = 1
		server.compression = 1000
		server.publish(fakeStreamMessages(0, 300, make([]byte, size))...)
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		synctest.Wait()
		sent := 300 - server.state().backlog
		msgs := receiveN(t, ctx, sub, sent)
		synctest.Wait()
		require.Zero(t, server.state().open)

		var counts []int64
		for i, msg := range msgs {
			msg.Ack()
			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			st := server.state()
			if len(counts) == 0 || counts[len(counts)-1] != st.openMessages {
				counts = append(counts, st.openMessages)
			}
			if _, bytes := mqs.GCPStreamUnsettled(sub); st.open > 0 {
				assert.Less(t, bytes, int64(limit), "after %d acks", i+1)
			}
		}
		time.Sleep(time.Minute)
		st := server.state()
		assert.Equal(t, []int64{0, 6, 10, 12}, counts)
		assert.EqualValues(t, 12, st.openMessages)
		assert.Equal(t, 3, st.open)
		assert.Empty(t, st.nacked)
	})
}

// Large messages stay with their handlers while small ones read between them
// are settled at once: the count follows the size of what is unsettled, not
// only of what was read last.
func TestGCPPubSubStream_FitsTheCountToWhatIsUnsettled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 64 << 20
		ctx := context.Background()
		server := newFakeStreamServer()
		server.pipeBytes = 1
		server.compression = 1000
		server.publish(fakeStreamMessages(0, 8, make([]byte, 1<<10))...)
		server.publish(fakeStreamMessages(8, 100, make([]byte, 5<<20))...)
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		for _, msg := range receiveN(t, ctx, sub, 8) {
			msg.Ack()
		}
		synctest.Wait()
		require.Zero(t, server.state().open, "13 large messages reach the limit")
		unsettled, _ := mqs.GCPStreamUnsettled(sub)
		large := receiveN(t, ctx, sub, unsettled)
		for _, msg := range large[:len(large)-6] {
			msg.Ack()
			synctest.Wait()
		}
		st := server.state()
		require.Len(t, st.streams, 2)
		assert.EqualValues(t, 6, st.streams[1].maxMessages, "(64 - 30) MiB / 5 MiB, with small messages among the last 16 read")
		for _, msg := range large[len(large)-6:] {
			msg.Ack()
		}
		time.Sleep(time.Minute)
		st = server.state()
		assert.EqualValues(t, 12, st.openMessages)
		_, bytes := mqs.GCPStreamUnsettled(sub)
		assert.Less(t, bytes, int64(limit))

		// Once none of the last 16 messages read is large, the large ones
		// still with their handlers no longer hold the count down.
		held := receiveN(t, ctx, sub, 12)
		synctest.Wait()
		for _, msg := range held[:4] {
			msg.Ack()
		}
		synctest.Wait()
		rest := receiveN(t, ctx, sub, 4)
		server.mu.Lock()
		server.backlog = nil
		server.mu.Unlock()
		for i := range 16 {
			server.publish(fakeStreamMessages(1000+i, 1, make([]byte, 1<<10))...)
		}
		for _, msg := range rest[:4] {
			msg.Ack()
		}
		for _, msg := range receiveN(t, ctx, sub, 16) {
			msg.Ack()
		}
		time.Sleep(2 * mqs.GCPStreamResizeAfter)
		st = server.state()
		unsettled, _ = mqs.GCPStreamUnsettled(sub)
		require.Equal(t, 8, unsettled)
		assert.EqualValues(t, 1100, st.openMessages, "8 large messages unsettled, the last 16 read small")
		for _, msg := range held[4:] {
			msg.Ack()
		}
	})
}

// After large messages the count goes back up once the hold-off since the
// last close for size has passed and the recent messages have been small for
// a second. The streams fitted for large messages carry less than an eighth
// of the new count, so one stream with the whole count replaces them. The
// hold-off is the same after every close.
func TestGCPPubSubStream_GrowsBackWhenMessagesAreSmall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 64 << 20
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		next := 0
		handle := func(n, size int) {
			for range n {
				server.publish(fakeStreamMessages(next, 1, make([]byte, size))...)
				next++
				receiveN(t, ctx, sub, 1)[0].Ack()
			}
			synctest.Wait()
		}

		const holdoff = mqs.GCPStreamGrowHoldoff
		for range 3 {
			time.Sleep(100 * time.Millisecond)
			before := len(server.state().streams)
			server.publish(fakeStreamMessages(next, 3, make([]byte, 5<<20))...)
			next += 3
			large := receiveN(t, ctx, sub, 3)
			time.Sleep(mqs.GCPStreamCheckEvery + mqs.GCPStreamResizeAfter)
			synctest.Wait()
			closed := server.state().streams[before-1].endedAt
			require.False(t, closed.IsZero())
			for _, msg := range large {
				msg.Ack()
			}
			time.Sleep(mqs.GCPStreamResizeAfter)
			synctest.Wait()
			fitted := server.state().openMessages
			assert.Less(t, fitted, int64(70), "sized for the recent messages")
			assert.Positive(t, fitted)

			handle(200, 1<<10)
			time.Sleep(time.Until(closed.Add(holdoff + mqs.GCPStreamResizeAfter - time.Millisecond)))
			handle(200, 1<<10)
			assert.Equal(t, fitted, server.state().openMessages, "grew during the hold-off")

			time.Sleep(time.Millisecond)
			synctest.Wait()
			st := server.state()
			assert.EqualValues(t, 1100, st.openMessages, "did not grow after the hold-off")
			grown := st.streams[len(st.streams)-1]
			assert.EqualValues(t, 1100, grown.maxMessages)
			assert.Equal(t, 1, st.open, "the fitted streams were kept")
			assert.Equal(t, holdoff+mqs.GCPStreamResizeAfter, grown.openedAt.Sub(closed))
			assert.Empty(t, st.nacked)
			handle(200, 1<<10)
			assert.Len(t, server.state().streams, len(st.streams))
		}
	})
}

// A change in message size that moves the count by less than an eighth opens
// no stream; a larger one that lasts a second opens one for the difference,
// and the streams together stay within the message limit.
func TestGCPPubSubStream_FollowsTheSizeOfRecentMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		sub := streamSubscribe(ctx, server, 1100, 64<<20)
		defer sub.Shutdown(ctx)

		next := 0
		handle := func(size int) {
			server.publish(fakeStreamMessages(next, 16, make([]byte, size))...)
			next += 16
			for _, msg := range receiveN(t, ctx, sub, 16) {
				msg.Ack()
			}
			synctest.Wait()
		}

		handle(100 << 10)
		server.endStreams(status.Error(codes.Unavailable, "stream ended"))
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 2)
		assert.EqualValues(t, 655, st.streams[1].maxMessages, "64 MiB / 100 KiB")

		handle(95 << 10)
		time.Sleep(time.Minute)
		assert.Len(t, server.state().streams, 2, "34 more messages fit")

		handle(50 << 10)
		time.Sleep(mqs.GCPStreamResizeAfter - time.Millisecond)
		synctest.Wait()
		require.Len(t, server.state().streams, 2)
		time.Sleep(time.Millisecond)
		synctest.Wait()
		st = server.state()
		require.Len(t, st.streams, 3)
		assert.EqualValues(t, 445, st.streams[2].maxMessages)
		assert.EqualValues(t, 1100, st.openMessages)
	})
}

func TestGCPPubSubStream_OversizedMessageGetsThrough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		server.pipeBytes = 1
		server.publish(fakeStreamMessages(0, 3, make([]byte, 3<<20))...)
		sub := streamSubscribe(ctx, server, 1100, 1<<20)
		defer sub.Shutdown(ctx)

		for i := range 3 {
			msg, err := sub.Receive(ctx)
			require.NoError(t, err)
			assert.Equal(t, fmt.Sprintf("m-%d", i), msg.ID)
			synctest.Wait()
			assert.Zero(t, server.state().open, "a stream was open while over the limit")
			msg.Ack()
			synctest.Wait()
		}
		st := server.state()
		require.Len(t, st.streams, 3)
		for _, stream := range st.streams[1:] {
			assert.EqualValues(t, 1, stream.maxMessages)
		}
		assert.LessOrEqual(t, st.peak, int64(2*3<<20), "the first message and the one sent behind it")
	})
}

// Through the real consumer with handlers that hold their messages: what
// the process has read and not settled stays under the limit plus what was in
// the pipe when a stream closed.
func TestGCPPubSubStream_BoundsBytesReadAndNotSettled(t *testing.T) {
	const (
		budget = 64 << 20
		pipe   = 16 << 20
	)
	for _, tc := range []struct {
		name        string
		total       int
		size        int
		perResponse int
		handler     time.Duration
	}{
		{"5 MiB", 120, 5 << 20, 1, 5 * time.Second},
		{"9 MiB", 60, 9 << 20, 1, 5 * time.Second},
		{"100 KiB", 3000, 100 << 10, 10, time.Second},
		{"1 KiB", 5000, 1 << 10, 100, 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				server := newFakeStreamServer()
				server.pipeBytes = pipe
				server.compression = 1000
				server.perResponse = tc.perResponse
				server.publish(fakeStreamMessages(0, tc.total, make([]byte, tc.size))...)
				sub := streamSubscribe(ctx, server, 1100, budget)

				var mu sync.Mutex
				var peak int64
				server.mu.Lock()
				server.beforeRecv = func() {
					_, bytes := mqs.GCPStreamUnsettled(sub)
					mu.Lock()
					peak = max(peak, bytes)
					mu.Unlock()
				}
				server.mu.Unlock()
				handled := map[string]int{}
				var handling, handlingPeak int64
				handler := handlerFunc(func(_ context.Context, msg *mqs.Message) error {
					mu.Lock()
					handling += int64(len(msg.Body))
					handlingPeak = max(handlingPeak, handling)
					mu.Unlock()
					time.Sleep(tc.handler)
					mu.Lock()
					handling -= int64(len(msg.Body))
					handled[msg.ID]++
					done := len(handled) == tc.total
					mu.Unlock()
					msg.Ack()
					if done {
						cancel()
					}
					return nil
				})
				err := consumer.New(sub, handler, consumer.WithConcurrency(1100), consumer.WithMaxBytes(budget)).Run(ctx)
				require.ErrorIs(t, err, context.Canceled)
				require.NoError(t, sub.Shutdown(context.Background()))

				require.Len(t, handled, tc.total)
				for id, n := range handled {
					assert.Equal(t, 1, n, "message %s handled %d times", id, n)
				}
				st := server.state()
				assert.Len(t, st.acked, tc.total)
				assert.Empty(t, st.nacked)
				counts := make([]int64, len(st.streams))
				for i, s := range st.streams {
					counts[i] = s.maxMessages
				}
				t.Logf("peak read and not settled %d, peak handled %d, stream message limits %v", peak, handlingPeak, counts)
				assert.Less(t, peak, int64(budget+pipe+2*tc.perResponse*tc.size), "read and not settled")
				assert.Less(t, handlingPeak, int64(budget+tc.size), "handled at once")
			})
		})
	}
}

func TestGCPPubSubStream_AckDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 3, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)
		start := time.Now()

		first, second := receiveN(t, ctx, sub, 1)[0], receiveN(t, ctx, sub, 1)[0]

		// The third message waits for Receive longer than the visibility
		// timeout; the first two are with their handlers.
		time.Sleep(75 * time.Second)
		third, err := sub.Receive(ctx)
		require.NoError(t, err)
		assert.Equal(t, "m-2", third.ID)
		synctest.Wait()

		st := server.state()
		last := start
		var atReceipt []string
		for len(st.modAcks) > 0 && st.modAcks[0].at.Equal(start) {
			atReceipt = append(atReceipt, st.modAcks[0].ackIDs...)
			st.modAcks = st.modAcks[1:]
		}
		assert.ElementsMatch(t, []string{"ack-0", "ack-1", "ack-2"}, atReceipt, "each message gets the visibility timeout when it is read")
		require.NotEmpty(t, st.modAcks)
		for _, m := range st.modAcks {
			assert.Equal(t, []string{"ack-2"}, m.ackIDs, "only the waiting message is extended")
			assert.EqualValues(t, fakeStreamVisibilityTimeout/time.Second, m.seconds)
			assert.Less(t, m.at.Sub(last), fakeStreamVisibilityTimeout, "the waiting message's deadline lapsed")
			last = m.at
		}
		assert.Equal(t, time.Now(), last, "a message that waited gets the full visibility timeout when handed over")
		assert.Empty(t, st.nacked)
		first.Ack()
		second.Ack()
		third.Ack()
	})
}

func TestGCPPubSubStream_ExpiredMessageFreesItsSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 1 << 20
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 1, make([]byte, limit))...)
		sub := streamSubscribe(ctx, server, 10, limit)
		defer sub.Shutdown(ctx)

		receiveN(t, ctx, sub, 1)
		synctest.Wait()
		require.Zero(t, server.state().open)

		start := time.Now()
		time.Sleep(fakeStreamVisibilityTimeout + fakeStreamVisibilityTimeout/3)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 2, "the unsettled message's bytes were not freed at its deadline")
		assert.GreaterOrEqual(t, st.streams[1].openedAt.Sub(start), fakeStreamVisibilityTimeout)
	})
}

func TestGCPPubSubStream_ReconnectsWithBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		unavailable := status.Error(codes.Unavailable, "try again")
		server.failNext = []error{unavailable, unavailable, unavailable, io.EOF}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)

		start := time.Now()
		msg, err := sub.Receive(ctx)
		require.NoError(t, err, "a retryable stream error reached Receive")
		msg.Ack()
		st := server.state()
		require.Len(t, st.streams, 5)
		assert.Equal(t, (100+200+400+800)*time.Millisecond, time.Since(start))
		assert.EqualValues(t, 10, st.streams[4].maxMessages)

		// A stream that delivered starts the back-off over.
		server.endStreams(unavailable)
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		assert.Len(t, server.state().streams, 6)
	})
}

// A stream that stayed open is not a failed attempt: an idle queue whose
// stream Pub/Sub ends now and then reconnects at once every time.
func TestGCPPubSubStream_IdleStreamEndsDoNotBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)

		for i := range 12 {
			time.Sleep(30 * time.Minute)
			server.endStreams(status.Error(codes.Unavailable, "stream ended"))
			time.Sleep(mqs.GCPStreamBackoffMin)
			synctest.Wait()
			require.Len(t, server.state().streams, i+2, "no stream %v after idle stream %d ended", mqs.GCPStreamBackoffMin, i+1)
		}
	})
}

// A stream that ends while handlers are busy is replaced by one with the
// whole message limit. The limit is kept at hand-over until the handlers of
// the old stream are done.
func TestGCPPubSubStream_ReconnectsWithTheMessageLimitWhileHandlersAreBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 40, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 64<<20)
		defer sub.Shutdown(ctx)

		busy := receiveN(t, ctx, sub, 10)
		synctest.Wait()
		server.endStreams(status.Error(codes.Unavailable, "stream ended"))
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 2)
		assert.EqualValues(t, 10, st.streams[1].maxMessages)

		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		_, err := sub.Receive(waitCtx)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded, "an 11th message was handed over")

		for round := range 3 {
			for _, msg := range busy {
				msg.Ack()
			}
			busy = receiveN(t, ctx, sub, 10)
			synctest.Wait()
			assert.Len(t, server.state().streams, 2, "round %d", round)
		}
		for _, msg := range busy {
			msg.Ack()
		}
	})
}

type flakyDeadlines struct {
	*fakeStreamServer
	mu     sync.Mutex
	failAt time.Time
	delay  time.Duration
	failed int
	nacked []time.Time
}

func (f *flakyDeadlines) ModifyAckDeadline(ctx context.Context, req *pubsubpb.ModifyAckDeadlineRequest) error {
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	f.mu.Lock()
	fail := req.AckDeadlineSeconds > 0 && time.Now().Equal(f.failAt)
	if fail {
		f.failed++
	}
	if req.AckDeadlineSeconds == 0 {
		f.nacked = append(f.nacked, time.Now())
	}
	delay := f.delay
	f.mu.Unlock()
	if fail {
		return status.Error(codes.DeadlineExceeded, "too slow")
	}
	if req.AckDeadlineSeconds > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
	}
	return f.fakeStreamServer.ModifyAckDeadline(ctx, req)
}

// A deadline extension that fails is sent again before the message's deadline
// at Pub/Sub runs out.
func TestGCPPubSubStream_RetriesAFailedExtension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		start := time.Now()
		client := &flakyDeadlines{fakeStreamServer: server, failAt: start.Add(20 * time.Second)}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := mqs.GCPStreamSubscribe(ctx, client, fakeStreamVisibilityTimeout, mqs.WithConcurrency(10), mqs.WithMaxBytes(1<<20))
		defer sub.Shutdown(ctx)

		time.Sleep(65 * time.Second)
		synctest.Wait()
		assert.Equal(t, 1, client.failed)
		last := start
		var at []time.Duration
		for _, m := range server.state().modAcks {
			assert.Less(t, m.at.Sub(last), fakeStreamVisibilityTimeout, "the waiting message's deadline lapsed")
			last = m.at
			at = append(at, m.at.Sub(start))
		}
		assert.Equal(t, []time.Duration{0, 21 * time.Second, 40 * time.Second, 60 * time.Second}, at)
	})
}

// A failed deadline change is not sent again for a message settled since.
func TestGCPPubSubStream_DropsAFailedExtensionOfASettledMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		client := &flakyDeadlines{fakeStreamServer: server, failAt: time.Now()}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := mqs.GCPStreamSubscribe(ctx, client, fakeStreamVisibilityTimeout, mqs.WithConcurrency(10), mqs.WithMaxBytes(1<<20))
		defer sub.Shutdown(ctx)

		receiveN(t, ctx, sub, 1)[0].Nack()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		st := server.state()
		assert.Equal(t, []string{"ack-0"}, st.nacked)
		assert.Empty(t, st.modAcks, "the deadline was set after the nack")
	})
}

// A nack goes out after the deadline changes queued with it: a deadline
// change that lands after the nack takes the message back.
func TestGCPPubSubStream_NacksAfterDeadlineChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		client := &flakyDeadlines{fakeStreamServer: server, delay: time.Second}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := mqs.GCPStreamSubscribe(ctx, client, fakeStreamVisibilityTimeout, mqs.WithConcurrency(10), mqs.WithMaxBytes(1<<20))
		defer sub.Shutdown(ctx)
		start := time.Now()

		// While the first message's deadline is being set, it is nacked and a
		// second one is read: the nack and the second deadline go out together.
		synctest.Wait()
		receiveN(t, ctx, sub, 1)[0].Nack()
		server.publish(fakeStreamMessages(1, 1, []byte("x"))...)
		time.Sleep(3 * time.Second)
		synctest.Wait()

		modAcks := server.state().modAcks
		require.Len(t, modAcks, 2)
		assert.Equal(t, 2*time.Second, modAcks[1].at.Sub(start))
		require.Len(t, client.nacked, 1)
		assert.Equal(t, 2*time.Second, client.nacked[0].Sub(start), "the nack did not wait for the deadline change")
	})
}

func TestGCPPubSubStream_PermanentErrorReachesReceive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.failNext = []error{status.Error(codes.PermissionDenied, "no")}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)

		_, err := sub.Receive(ctx)
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		msg, err := sub.Receive(ctx)
		require.NoError(t, err)
		msg.Ack()
	})
}

// When the context passed to Subscribe ends, the stream is half-closed and
// what Pub/Sub had sent is read and returned with a nack once the stream has
// ended. Handlers still running ack as usual.
func TestGCPPubSubStream_StopsAtContextEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 12, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(context.Background())

		handling := receiveN(t, ctx, sub, 2)
		synctest.Wait()
		cancel()
		synctest.Wait()

		st := server.state()
		require.Len(t, st.streams, 1)
		assert.True(t, st.streams[0].halfClosed)
		assert.False(t, st.streams[0].open)
		assert.Len(t, st.nacked, 8, "read and not handed over")
		assert.Equal(t, 2, st.backlog)
		_, err := sub.Receive(context.Background())
		assert.Error(t, err)

		handling[0].Ack()
		synctest.Wait()
		assert.Equal(t, []string{"ack-0"}, server.state().acked)

		time.Sleep(20 * time.Second)
		assert.Len(t, server.state().streams, 1, "a stream was opened after receiving stopped")

		require.NoError(t, sub.Shutdown(context.Background()))
		st = server.state()
		assert.Len(t, st.nacked, 9, "the unsettled message is returned at shutdown")
		assert.Contains(t, st.nacked, "ack-1")
		assert.True(t, st.closed)
	})
}

// A stream Pub/Sub does not end after the half-close is cancelled.
func TestGCPPubSubStream_CancelsAStreamThatDoesNotEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.ignoreHalfClose = true
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		synctest.Wait()

		start := time.Now()
		require.NoError(t, sub.Shutdown(ctx))
		assert.Equal(t, mqs.GCPStreamDrainTimeout, time.Since(start))
		assert.False(t, server.state().streams[0].open)
	})
}

// Stopping does not wait for a stream that is still being opened.
func TestGCPPubSubStream_StopCancelsAnOpenInProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.blockOpen = true
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		synctest.Wait()

		start := time.Now()
		require.NoError(t, sub.Shutdown(ctx))
		assert.Zero(t, time.Since(start))
		assert.Zero(t, server.state().open)
	})
}

// No stream opens while one closed at the limit is still being read: what it
// delivers until it ends counts against the limit first.
func TestGCPPubSubStream_OpensNoStreamWhileAClosedOneIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 1 << 20
		ctx := context.Background()
		server := newFakeStreamServer()
		server.ignoreHalfClose = true
		server.publish(fakeStreamMessages(0, 1, make([]byte, limit))...)
		sub := streamSubscribe(ctx, server, 10, limit)
		defer sub.Shutdown(ctx)

		msg := receiveN(t, ctx, sub, 1)[0]
		synctest.Wait()
		closed := time.Now()
		msg.Ack()
		time.Sleep(mqs.GCPStreamDrainTimeout - time.Second)
		synctest.Wait()
		require.Len(t, server.state().streams, 1)
		time.Sleep(time.Second)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 2)
		assert.Equal(t, mqs.GCPStreamDrainTimeout, st.streams[1].openedAt.Sub(closed))
	})
}

// A stream opened beside open ones asks Pub/Sub for the bytes its message
// count needs at the current size, not for the whole limit again, and for no
// less than one message of the largest size Pub/Sub accepts.
func TestGCPPubSubStream_SizesAnAdditionalStreamToItsCount(t *testing.T) {
	const limit = 64 << 20
	for _, tc := range []struct {
		name     string
		size     int
		maxBytes int64
	}{
		{"count x size", 50 << 10, 445 * (50 << 10)},
		{"one largest message", 10 << 10, mqs.GCPMaxMessageBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				server := newFakeStreamServer()
				server.compression = 1000
				sub := streamSubscribe(ctx, server, 1100, limit)
				defer sub.Shutdown(ctx)

				next := 0
				handle := func(size int) {
					server.publish(fakeStreamMessages(next, 16, make([]byte, size))...)
					next += 16
					for _, msg := range receiveN(t, ctx, sub, 16) {
						msg.Ack()
					}
					synctest.Wait()
				}

				handle(100 << 10)
				server.endStreams(status.Error(codes.Unavailable, "stream ended"))
				time.Sleep(mqs.GCPStreamBackoffMin)
				synctest.Wait()
				st := server.state()
				require.Len(t, st.streams, 2)
				assert.EqualValues(t, 655, st.streams[1].maxMessages)
				assert.EqualValues(t, limit, st.streams[1].maxBytes, "the only stream gets the whole limit")

				handle(tc.size)
				time.Sleep(mqs.GCPStreamResizeAfter)
				synctest.Wait()
				st = server.state()
				require.Len(t, st.streams, 3)
				assert.EqualValues(t, 445, st.streams[2].maxMessages)
				assert.EqualValues(t, tc.maxBytes, st.streams[2].maxBytes)
				assert.Equal(t, 2, st.open)
			})
		})
	}
}

// One large message with its handler among small ones does not size the
// count: the size of what is unsettled is used from two messages on.
func TestGCPPubSubStream_OneUnsettledMessageDoesNotSizeTheCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			limit = 64 << 20
			large = 5 << 20
			small = 1 << 10
		)
		ctx := context.Background()
		server := newFakeStreamServer()
		server.compression = 1000
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		server.publish(fakeStreamMessages(0, 1, make([]byte, large))...)
		held := receiveN(t, ctx, sub, 1)[0]
		server.publish(fakeStreamMessages(1, 15, make([]byte, small))...)
		for _, msg := range receiveN(t, ctx, sub, 15) {
			msg.Ack()
		}
		synctest.Wait()

		server.endStreams(status.Error(codes.Unavailable, "stream ended"))
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		st := server.state()
		require.Len(t, st.streams, 2)
		mean := int64(large+15*small) / 16
		assert.EqualValues(t, (limit-1-large)/mean, st.streams[1].maxMessages, "(64 - 5) MiB / mean of the last 16 read")

		// With a second large message unsettled their size counts.
		server.publish(fakeStreamMessages(16, 1, make([]byte, large))...)
		second := receiveN(t, ctx, sub, 1)[0]
		synctest.Wait()
		server.endStreams(status.Error(codes.Unavailable, "stream ended"))
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		st = server.state()
		require.Len(t, st.streams, 3)
		assert.EqualValues(t, 10, st.streams[2].maxMessages, "(64 - 10) MiB / 5 MiB")
		held.Ack()
		second.Ack()
	})
}

// Streams are closed for size when their count is more than twice what fits,
// not before: a count that was opened at what fits stays.
func TestGCPPubSubStream_ClosesForSizeAboveTwiceWhatFits(t *testing.T) {
	for _, tc := range []struct {
		count  int
		closes bool
	}{
		{24, false},
		{25, true},
	} {
		t.Run(fmt.Sprint(tc.count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				server := newFakeStreamServer()
				server.compression = 1000
				server.publish(fakeStreamMessages(0, 3, make([]byte, 5<<20))...)
				sub := streamSubscribe(ctx, server, tc.count, 64<<20)
				defer sub.Shutdown(ctx)

				// 12 messages of 5 MiB fit under 64 MiB.
				for _, msg := range receiveN(t, ctx, sub, 3) {
					msg.Ack()
				}
				time.Sleep(time.Minute)
				st := server.state()
				assert.Equal(t, !tc.closes, st.streams[0].open)
				if tc.closes {
					require.Len(t, st.streams, 2)
					assert.EqualValues(t, 12, st.streams[1].maxMessages)
				} else {
					assert.Len(t, st.streams, 1)
				}
			})
		})
	}
}

// A stream whose count was decided before the others were closed at the limit
// is not kept: nothing is read from it.
func TestGCPPubSubStream_DropsAStreamOpenedAcrossALimitClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 64 << 20
		ctx := context.Background()
		server := newFakeStreamServer()
		sub := streamSubscribe(ctx, server, 1100, limit)
		defer sub.Shutdown(ctx)

		next := 0
		handle := func(size int) {
			server.publish(fakeStreamMessages(next, 16, make([]byte, size))...)
			next += 16
			for _, msg := range receiveN(t, ctx, sub, 16) {
				msg.Ack()
			}
			synctest.Wait()
		}
		handle(100 << 10)
		server.endStreams(status.Error(codes.Unavailable, "stream ended"))
		time.Sleep(mqs.GCPStreamBackoffMin)
		synctest.Wait()
		require.Len(t, server.state().streams, 2)

		// Smaller messages for a second: a stream for 445 more is being
		// opened when large ones take the open stream to the limit.
		server.mu.Lock()
		server.openDelay = 500 * time.Millisecond
		server.mu.Unlock()
		handle(50 << 10)
		time.Sleep(mqs.GCPStreamResizeAfter + 100*time.Millisecond)
		synctest.Wait()
		require.Len(t, server.state().streams, 2, "the open is not in progress")
		server.publish(fakeStreamMessages(next, 20, make([]byte, 5<<20))...)
		synctest.Wait()
		st := server.state()
		require.Zero(t, st.open)
		require.Equal(t, 7, st.backlog, "13 messages reach the limit")

		time.Sleep(time.Minute)
		st = server.state()
		require.Len(t, st.streams, 3)
		assert.EqualValues(t, 445, st.streams[2].maxMessages)
		assert.False(t, st.streams[2].open)
		assert.False(t, st.streams[2].halfClosed, "the stream was kept and closed later")
		unsettled, _ := mqs.GCPStreamUnsettled(sub)
		assert.Equal(t, 13, unsettled, "messages were read from the late stream")
	})
}

// Nacks have their own timeout: a deadline change that used up its timeout
// does not fail the nacks sent after it.
func TestGCPPubSubStream_NacksAfterASlowDeadlineChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		client := &flakyDeadlines{fakeStreamServer: server, delay: time.Minute}
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := mqs.GCPStreamSubscribe(ctx, client, fakeStreamVisibilityTimeout, mqs.WithConcurrency(10), mqs.WithMaxBytes(1<<20))
		defer sub.Shutdown(ctx)
		start := time.Now()

		// The nack is queued with the second message's deadline change, which
		// starts when the first one has timed out and times out as well.
		synctest.Wait()
		receiveN(t, ctx, sub, 1)[0].Nack()
		server.publish(fakeStreamMessages(1, 1, []byte("x"))...)
		time.Sleep(2*mqs.GCPSettleTimeout + time.Second)
		synctest.Wait()

		assert.Equal(t, []string{"ack-0"}, server.state().nacked)
		require.Len(t, client.nacked, 1)
		assert.Equal(t, 2*mqs.GCPSettleTimeout, client.nacked[0].Sub(start))
	})
}

func TestGCPPubSubStream_JoinsASecondCopyOfAnUnsettledMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)

		first := receiveN(t, ctx, sub, 1)[0]
		require.Equal(t, "m-0", first.ID)

		// Pub/Sub sends m-0 again with a new ack ID while the handler has the first copy, then a new message.
		server.publish(&pubsubpb.ReceivedMessage{AckId: "ack-0-again", Message: &pubsubpb.PubsubMessage{MessageId: "m-0", Data: []byte("x")}})
		server.publish(fakeStreamMessages(1, 1, []byte("x"))...)
		next := receiveN(t, ctx, sub, 1)[0]
		assert.Equal(t, "m-1", next.ID, "the second copy of m-0 was handed to a handler")
		synctest.Wait()

		var extended []string
		for _, m := range server.state().modAcks {
			extended = append(extended, m.ackIDs...)
		}
		assert.Contains(t, extended, "ack-0-again", "the second copy's ack ID gets the visibility timeout")

		first.Ack()
		next.Ack()
		synctest.Wait()
		st := server.state()
		assert.ElementsMatch(t, []string{"ack-0", "ack-0-again", "ack-1"}, st.acked)
		assert.Empty(t, st.nacked)
		n, bytes := mqs.GCPStreamUnsettled(sub)
		assert.Zero(t, n)
		assert.Zero(t, bytes, "the second copy's body stays counted")

		// Once the first copy is settled a later delivery is a normal message again.
		server.publish(&pubsubpb.ReceivedMessage{AckId: "ack-0-third", Message: &pubsubpb.PubsubMessage{MessageId: "m-0", Data: []byte("x")}})
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		third, err := sub.Receive(rctx)
		require.NoError(t, err)
		assert.Equal(t, "m-0", third.ID)
		third.Nack()
		synctest.Wait()
		assert.Equal(t, []string{"ack-0-third"}, server.state().nacked)
	})
}

func TestGCPPubSubStream_NackSettlesBothCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		server.publish(fakeStreamMessages(0, 1, []byte("x"))...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)
		first := receiveN(t, ctx, sub, 1)[0]
		server.publish(&pubsubpb.ReceivedMessage{AckId: "ack-0-again", Message: &pubsubpb.PubsubMessage{MessageId: "m-0", Data: []byte("x")}})
		synctest.Wait()
		first.Nack()
		synctest.Wait()
		assert.ElementsMatch(t, []string{"ack-0", "ack-0-again"}, server.state().nacked)
	})
}

func streamCopy(ackID, id string, data []byte) *pubsubpb.ReceivedMessage {
	return &pubsubpb.ReceivedMessage{AckId: ackID, Message: &pubsubpb.PubsubMessage{MessageId: id, Data: data}}
}

// A copy that arrives while the first is still waiting for a handler.
func TestGCPPubSubStream_JoinsACopyOfAWaitingMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		body := make([]byte, 100)
		server.publish(fakeStreamMessages(0, 1, body)...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)
		synctest.Wait()
		server.publish(streamCopy("ack-0-again", "m-0", body))
		synctest.Wait()
		n, bytes := mqs.GCPStreamUnsettled(sub)
		assert.Equal(t, 1, n)
		assert.Equal(t, int64(100), bytes, "the copy's body is not counted")

		// Waiting past several lease ticks: both ack IDs keep being extended.
		time.Sleep(3 * fakeStreamVisibilityTimeout)
		synctest.Wait()
		assert.Empty(t, server.state().nacked)
		first := receiveN(t, ctx, sub, 1)[0]
		first.Ack()
		synctest.Wait()
		assert.ElementsMatch(t, []string{"ack-0", "ack-0-again"}, server.state().acked)
		n, bytes = mqs.GCPStreamUnsettled(sub)
		assert.Zero(t, n)
		assert.Zero(t, bytes)
	})
}

// The handler runs past the lease; the redelivery is a normal message, a
// further copy joins it, and the late ack of the first does not disturb it.
func TestGCPPubSubStream_HandlesACopyAfterTheLeaseExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		server := newFakeStreamServer()
		body := make([]byte, 100)
		server.publish(fakeStreamMessages(0, 1, body)...)
		sub := streamSubscribe(ctx, server, 10, 1<<20)
		defer sub.Shutdown(ctx)
		first := receiveN(t, ctx, sub, 1)[0]
		server.publish(streamCopy("ack-0-b", "m-0", body))
		synctest.Wait()

		time.Sleep(2 * fakeStreamVisibilityTimeout)
		synctest.Wait()
		n, bytes := mqs.GCPStreamUnsettled(sub)
		assert.Zero(t, n, "expired")
		assert.Zero(t, bytes)

		server.publish(streamCopy("ack-0-c", "m-0", body))
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		second, err := sub.Receive(rctx)
		require.NoError(t, err, "the redelivery after expiry is handled")
		assert.Equal(t, "m-0", second.ID)

		first.Ack() // late
		synctest.Wait()
		server.publish(streamCopy("ack-0-d", "m-0", body))
		synctest.Wait()
		rctx2, cancel2 := context.WithTimeout(ctx, time.Second)
		defer cancel2()
		_, err = sub.Receive(rctx2)
		assert.Error(t, err, "ack-0-d joins the second copy, not handed out")
		second.Ack()
		synctest.Wait()
		assert.ElementsMatch(t, []string{"ack-0", "ack-0-b", "ack-0-c", "ack-0-d"}, server.state().acked)
		n, bytes = mqs.GCPStreamUnsettled(sub)
		assert.Zero(t, n)
		assert.Zero(t, bytes)
	})
}

type batchingHandler struct {
	b *batcher.Batcher[*mqs.Message]
}

func (h batchingHandler) Handle(ctx context.Context, msg *mqs.Message) error {
	return h.b.Add(ctx, msg)
}

// A consumer that settles in batches, as the log queue does: the stream fits
// what it reads to the byte limit and stops just short of it, so a batch that
// is written at half the limit never waits for the batch timer.
func TestGCPPubSubStream_BatchesAtHalfTheLimitWithoutTheTimer(t *testing.T) {
	cases := []struct {
		name  string
		size  int
		limit int64
		total int
	}{
		{"messages divide the limit", 1000, 10_000, 60},
		{"with a remainder", 1000, 10_500, 60},
		{"three fit", 3000, 10_000, 60},
		{"one fits", 6000, 10_000, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				server := newFakeStreamServer()
				server.publish(fakeStreamMessages(0, tc.total, make([]byte, tc.size))...)
				sub := streamSubscribe(ctx, server, 1000, tc.limit)

				var acked atomic.Int64
				b, err := batcher.New(batcher.Config{MaxItems: 1000, MaxSize: (tc.limit + 1) / 2, MaxWait: time.Hour, MaxInFlight: 1},
					func(_ context.Context, msgs []*mqs.Message) {
						for _, m := range msgs {
							m.Ack()
						}
						acked.Add(int64(len(msgs)))
					}, batcher.WithSize(func(m *mqs.Message) int64 { return int64(len(m.Body)) }))
				require.NoError(t, err)

				done := make(chan error, 1)
				go func() {
					done <- consumer.New(sub, batchingHandler{b}, consumer.WithConcurrency(1000), consumer.WithMaxBytes(tc.limit)).Run(ctx)
				}()

				// The fake clock advances only when everything is blocked, and
				// far less than the batch timer: the stream's own short timers
				// run, the batcher's does not.
				// Only a tail smaller than half the limit is left for the timer.
				half := (tc.limit + 1) / 2
				left := func() int64 { return (int64(tc.total) - acked.Load()) * int64(tc.size) }
				start := time.Now()
				for left() >= half && time.Since(start) < time.Minute {
					time.Sleep(time.Second)
					synctest.Wait()
				}
				assert.Less(t, left(), half, "batches waited for the timer")

				cancel()
				<-done
				b.Close()
				sub.Shutdown(context.Background())
			})
		})
	}
}
