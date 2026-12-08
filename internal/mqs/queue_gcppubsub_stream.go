package mqs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	vkit "cloud.google.com/go/pubsub/apiv1"
	"cloud.google.com/go/pubsub/apiv1/pubsubpb"
	"go.uber.org/zap"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	gcpStreamSizeSamples    = 16
	gcpStreamResizeAfter    = time.Second
	gcpStreamCheckEvery     = 250 * time.Millisecond
	gcpStreamGrowHoldoff    = 2 * time.Second
	gcpStreamDrainTimeout   = 5 * time.Second
	gcpStreamKeepAlive      = 30 * time.Second
	gcpStreamRefreshAfter   = time.Second
	gcpStreamBackoffMin     = 100 * time.Millisecond
	gcpStreamBackoffMax     = time.Minute
	gcpStreamHealthyAfter   = 10 * time.Second
	gcpStreamMinAckDeadline = 10 * time.Second
	gcpStreamMaxAckDeadline = 600 * time.Second
	gcpSettleTimeout        = 10 * time.Second
	gcpSettleRetry          = time.Second
	gcpSettleBatch          = 2500
	gcpMaxMessageBytes      = 10_000_000

	gcpCloseLimit = "limit"
	gcpCloseRefit = "refit"
	gcpCloseMerge = "merge"
	gcpCloseStop  = "stop"
)

type gcpStream interface {
	Send(*pubsubpb.StreamingPullRequest) error
	Recv() (*pubsubpb.StreamingPullResponse, error)
	CloseSend() error
}

type gcpStreamClient interface {
	StreamingPull(context.Context) (gcpStream, error)
	Acknowledge(context.Context, *pubsubpb.AcknowledgeRequest) error
	ModifyAckDeadline(context.Context, *pubsubpb.ModifyAckDeadlineRequest) error
	Close() error
}

type gcpSubscriberClient struct {
	client  *vkit.SubscriberClient
	subName string
}

func (c *gcpSubscriberClient) StreamingPull(ctx context.Context) (gcpStream, error) {
	ctx = metadata.AppendToOutgoingContext(ctx, "x-goog-request-params", "subscription="+url.QueryEscape(c.subName))
	return c.client.StreamingPull(ctx)
}

func (c *gcpSubscriberClient) Acknowledge(ctx context.Context, req *pubsubpb.AcknowledgeRequest) error {
	return c.client.Acknowledge(ctx, req)
}

func (c *gcpSubscriberClient) ModifyAckDeadline(ctx context.Context, req *pubsubpb.ModifyAckDeadlineRequest) error {
	return c.client.ModifyAckDeadline(ctx, req)
}

func (c *gcpSubscriberClient) Close() error {
	return c.client.Close()
}

// gcpStreamSubscription reads Pub/Sub through StreamingPull streams whose
// message counts fit the byte limit at the size of recent messages. A stream
// is closed when unsettled bytes reach the limit or the sizes stop fitting,
// and reopened once enough is settled.
type gcpStreamSubscription struct {
	logger      *zap.Logger
	client      gcpStreamClient
	subName     string
	maxMessages int
	maxBytes    int64
	ackDeadline time.Duration

	stopCtx   context.Context
	stopOpens context.CancelFunc
	readers   sync.WaitGroup
	stopOnce  sync.Once
	ended     chan struct{}
	drained   chan struct{}
	settle    chan struct{}
	closing   chan struct{}
	loops     sync.WaitGroup
	closeOnce sync.Once
	closeErr  error

	mu           sync.Mutex
	changed      chan struct{}
	stopping     bool
	err          error
	waiting      []*gcpStreamMessage
	waitingBytes int64
	held         map[string]*gcpStreamMessage
	unsettled    map[string]*gcpStreamMessage // waiting and held, by message ID
	heldBytes    int64
	open         map[*gcpOpenStream]struct{}
	shrinking    int
	misfitSince  time.Time
	shortSince   time.Time
	sizeFloor    int64
	floorUntil   time.Time
	backoff      time.Duration
	retryAt      time.Time
	sizes        [gcpStreamSizeSamples]int64
	sizeNext     int
	sizeCount    int
	sizeSum      int64
	extend       []*gcpStreamMessage
	acks, nacks  []*gcpStreamMessage
}

type gcpOpenStream struct {
	stream   gcpStream
	cancel   context.CancelFunc
	count    int
	openedAt time.Time

	sendMu     sync.Mutex
	halfClosed bool

	closingFor string
	drainTimer *time.Timer
	lastSend   time.Time
	received   bool
	bytes      int64
}

type gcpStreamMessage struct {
	ackID    string
	id       string
	body     []byte
	size     int64
	readAt   time.Time
	leaseEnd time.Time
	stream   *gcpOpenStream
	gone     bool
	copies   []string // ack IDs of later deliveries that arrived while this one was unsettled
}

var _ Subscription = &gcpStreamSubscription{}
var _ ConcurrentSubscription = &gcpStreamSubscription{}

func newGCPStreamSubscription(ctx context.Context, projectID, subscriptionID string, o SubscribeOptions, ackDeadline time.Duration, clientOpts []option.ClientOption) (*gcpStreamSubscription, error) {
	var opts []option.ClientOption
	if addr := os.Getenv("PUBSUB_EMULATOR_HOST"); addr != "" {
		opts = []option.ClientOption{
			option.WithEndpoint(addr),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
			option.WithoutAuthentication(),
			option.WithTelemetryDisabled(),
			internaloption.SkipDialSettingsValidation(),
		}
	} else {
		opts = []option.ClientOption{
			option.WithGRPCConnectionPool(4),
			option.WithGRPCDialOption(grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 5 * time.Minute})),
		}
	}
	client, err := vkit.NewSubscriberClient(ctx, append(opts, clientOpts...)...)
	if err != nil {
		return nil, fmt.Errorf("create pubsub client: %w", err)
	}
	subName := fmt.Sprintf("projects/%s/subscriptions/%s", projectID, subscriptionID)
	return startGCPStreamSubscription(ctx, &gcpSubscriberClient{client: client, subName: subName}, projectID, subscriptionID, o, ackDeadline), nil
}

func startGCPStreamSubscription(ctx context.Context, client gcpStreamClient, projectID, subscriptionID string, o SubscribeOptions, ackDeadline time.Duration) *gcpStreamSubscription {
	logger := o.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	maxMessages := o.Concurrency
	if maxMessages <= 0 {
		maxMessages = 1000
	}
	s := &gcpStreamSubscription{
		logger:      logger.With(zap.String("subscription", subscriptionID)),
		client:      client,
		subName:     fmt.Sprintf("projects/%s/subscriptions/%s", projectID, subscriptionID),
		maxMessages: maxMessages,
		maxBytes:    o.MaxBytes,
		ackDeadline: min(max(ackDeadline.Truncate(time.Second), gcpStreamMinAckDeadline), gcpStreamMaxAckDeadline),
		ended:       make(chan struct{}),
		drained:     make(chan struct{}),
		settle:      make(chan struct{}, 1),
		closing:     make(chan struct{}),
		changed:     make(chan struct{}),
		held:        map[string]*gcpStreamMessage{},
		unsettled:   map[string]*gcpStreamMessage{},
		open:        map[*gcpOpenStream]struct{}{},
	}
	// Streams are not tied to ctx: at stop they are half-closed and read to
	// their end, so what Pub/Sub already sent can be returned.
	s.stopCtx, s.stopOpens = context.WithCancel(context.Background())
	s.loops.Add(2)
	go s.settleLoop()
	go s.leaseLoop()
	go s.run()
	go s.watch()
	go func() {
		select {
		case <-ctx.Done():
			s.stopReceiving()
		case <-s.drained:
		}
	}()
	return s
}

func (s *gcpStreamSubscription) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *gcpStreamSubscription) run() {
	defer close(s.ended)
	defer s.readers.Wait()
	for {
		count, maxBytes, ok := s.waitToOpen()
		if !ok {
			return
		}
		st, err := s.openStream(count, maxBytes)
		if err != nil {
			s.mu.Lock()
			backoff := s.failedLocked(err, false, time.Now())
			s.mu.Unlock()
			s.logFailure(err, backoff)
		} else if st != nil {
			s.readers.Go(func() {
				for {
					res, err := st.stream.Recv()
					if err != nil {
						s.streamEnded(st, err)
						return
					}
					s.received(st, res.GetReceivedMessages())
				}
			})
		}
	}
}

func gcpStreamRetryable(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	switch status.Code(err) {
	case codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted, codes.Internal, codes.Unavailable:
		return true
	}
	return false
}

func (s *gcpStreamSubscription) failedLocked(err error, healthy bool, now time.Time) time.Duration {
	if healthy {
		s.backoff = 0
	}
	if !now.Before(s.retryAt) {
		s.backoff = min(max(s.backoff*2, gcpStreamBackoffMin), gcpStreamBackoffMax)
		s.retryAt = now.Add(s.backoff)
	}
	if !gcpStreamRetryable(err) {
		s.err = err
	}
	s.notifyLocked()
	return s.backoff
}

func (s *gcpStreamSubscription) logFailure(err error, backoff time.Duration) {
	if gcpStreamRetryable(err) {
		s.logger.Info("gcp pubsub stream ended, reconnecting", zap.Error(err), zap.Duration("backoff", backoff))
	} else {
		s.logger.Warn("gcp pubsub stream failed", zap.Error(err), zap.Duration("backoff", backoff))
	}
}

func (s *gcpStreamSubscription) waitToOpen() (count int, maxBytes int64, ok bool) {
	for {
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return 0, 0, false
		}
		now := time.Now()
		var wake time.Duration
		switch {
		case s.shrinking > 0:
		case now.Before(s.retryAt):
			wake = s.retryAt.Sub(now)
		default:
			// Bytes held from streams that are closed or gone. Open streams'
			// own messages are covered by their message limits.
			others := s.heldBytes + s.waitingBytes
			for st := range s.open {
				others -= st.bytes
			}
			open := s.openCountLocked()
			full := s.fitLocked(0, now, false)
			count = s.fitLocked(others, now, false) - open
			switch {
			case count < max(1, (full-open+1)/2, full/8):
				s.shortSince = time.Time{}
				if now.Before(s.floorUntil) {
					wake = s.floorUntil.Sub(now)
				}
			case open == 0 || !s.shortSince.IsZero() && now.Sub(s.shortSince) >= gcpStreamResizeAfter:
				s.shortSince = time.Time{}
				maxBytes = s.maxBytes
				var halfClose func()
				switch {
				case open == 0:
				case open <= count/8:
					halfClose = s.closeAllLocked(gcpCloseMerge, now)
					count += open
				default:
					// A stream added beside open ones gets the bytes its count
					// needs at the current size, and at least one message of
					// the largest size Pub/Sub accepts. Before a close takes
					// effect each stream can deliver the smaller of its count
					// × the largest body and what Pub/Sub sends for this
					// allowance, which it counts on compressed size; that is
					// what can be read above the limit.
					maxBytes = min(max(int64(count)*s.estimateLocked(now, false), gcpMaxMessageBytes), s.maxBytes)
				}
				s.mu.Unlock()
				if halfClose != nil {
					halfClose()
				}
				return count, maxBytes, true
			case s.shortSince.IsZero():
				s.shortSince = now
				fallthrough
			default:
				wake = s.shortSince.Add(gcpStreamResizeAfter).Sub(now)
			}
		}
		changed := s.changed
		s.mu.Unlock()
		var timer <-chan time.Time
		if wake > 0 {
			timer = time.After(wake)
		}
		select {
		case <-changed:
		case <-timer:
		case <-s.stopCtx.Done():
			return 0, 0, false
		}
	}
}

func (s *gcpStreamSubscription) openCountLocked() int {
	count := 0
	for st := range s.open {
		count += st.count
	}
	return count
}

func (s *gcpStreamSubscription) estimateLocked(now time.Time, withoutLargest bool) int64 {
	var estimate int64
	if withoutLargest && s.sizeCount > 1 {
		estimate = (s.sizeSum - slices.Max(s.sizes[:s.sizeCount])) / int64(s.sizeCount-1)
	} else if !withoutLargest {
		if s.sizeCount > 0 {
			estimate = s.sizeSum / int64(s.sizeCount)
		}
		// Large messages stay unsettled longer than small ones, so the last
		// ones read can understate what is held. Capped at the largest recent
		// message so held large ones stop counting once none is being read.
		if unsettled := len(s.held) + len(s.waiting); unsettled > 1 && s.sizeCount > 0 {
			estimate = max(estimate, min((s.heldBytes+s.waitingBytes)/int64(unsettled), slices.Max(s.sizes[:s.sizeCount])))
		}
	}
	if now.Before(s.floorUntil) {
		estimate = max(estimate, s.sizeFloor)
	}
	return estimate
}

func (s *gcpStreamSubscription) observeLocked(size int64) {
	s.sizeSum += size - s.sizes[s.sizeNext]
	s.sizes[s.sizeNext] = size
	s.sizeNext = (s.sizeNext + 1) % gcpStreamSizeSamples
	s.sizeCount = min(s.sizeCount+1, gcpStreamSizeSamples)
}

func (s *gcpStreamSubscription) fitLocked(others int64, now time.Time, withoutLargest bool) int {
	fit := int64(s.maxMessages)
	if estimate := s.estimateLocked(now, withoutLargest); estimate > 0 {
		fit = min(fit, max(s.maxBytes-1-others, 0)/estimate)
	}
	// At least 1: a message larger than the free bytes still has to get
	// through.
	if others == 0 {
		fit = max(fit, 1)
	}
	return int(fit)
}

func (s *gcpStreamSubscription) checkCloseLocked(now time.Time, sizes bool) (halfClose func()) {
	if len(s.open) == 0 {
		return nil
	}
	if s.heldBytes+s.waitingBytes >= s.maxBytes {
		return s.closeAllLocked(gcpCloseLimit, now)
	}
	if !sizes {
		return nil
	}
	if s.openCountLocked() <= 2*s.fitLocked(0, now, true) {
		s.misfitSince = time.Time{}
		return nil
	}
	if s.misfitSince.IsZero() {
		s.misfitSince = now
	}
	if now.Sub(s.misfitSince) < gcpStreamResizeAfter {
		return nil
	}
	return s.closeAllLocked(gcpCloseRefit, now)
}

func (s *gcpStreamSubscription) closeAllLocked(reason string, now time.Time) (halfClose func()) {
	streams := slices.Collect(maps.Keys(s.open))
	fields := []zap.Field{
		zap.String("reason", reason), zap.Int("streams", len(streams)), zap.Int("max_messages", s.openCountLocked()),
		zap.Int64("unsettled_bytes", s.heldBytes+s.waitingBytes), zap.Int("unsettled", len(s.held)+len(s.waiting)),
		zap.Int64("size_estimate", s.estimateLocked(now, false)),
	}
	for _, st := range streams {
		st.closingFor = reason
		st.drainTimer = time.AfterFunc(gcpStreamDrainTimeout, st.cancel)
	}
	clear(s.open)
	s.misfitSince, s.shortSince = time.Time{}, time.Time{}
	if reason == gcpCloseLimit || reason == gcpCloseRefit {
		s.shrinking += len(streams)
		s.sizeFloor = s.estimateLocked(now, false)
		s.floorUntil = now.Add(gcpStreamGrowHoldoff)
	}
	return func() {
		s.logger.Info("gcp pubsub streams closing", fields...)
		for _, st := range streams {
			st.sendMu.Lock()
			st.halfClosed = true
			err := st.stream.CloseSend()
			st.sendMu.Unlock()
			if err != nil {
				st.cancel()
			}
		}
	}
}

func (s *gcpStreamSubscription) openStream(count int, maxBytes int64) (*gcpOpenStream, error) {
	ctx, cancel := context.WithCancel(context.Background())
	keep := context.AfterFunc(s.stopCtx, cancel)
	stream, err := s.client.StreamingPull(ctx)
	if err == nil {
		err = stream.Send(&pubsubpb.StreamingPullRequest{
			Subscription:             s.subName,
			StreamAckDeadlineSeconds: int32(s.ackDeadline / time.Second),
			MaxOutstandingMessages:   int64(count),
			MaxOutstandingBytes:      maxBytes,
		})
		if err != nil {
			if _, recvErr := stream.Recv(); recvErr != nil {
				err = recvErr
			}
		}
	}
	now := time.Now()
	st := &gcpOpenStream{stream: stream, cancel: cancel, count: count, openedAt: now, lastSend: now}
	s.mu.Lock()
	stopped := !keep()
	late := s.shrinking > 0 || s.heldBytes+s.waitingBytes >= s.maxBytes
	if err == nil && !stopped && !late {
		s.open[st] = struct{}{}
	}
	total, streams := s.openCountLocked(), len(s.open)
	s.mu.Unlock()
	if err != nil || stopped || late {
		cancel()
		if stopped {
			return nil, nil
		}
		if err == nil {
			s.logger.Info("gcp pubsub stream not kept, the streams were closed while it opened", zap.Int("max_messages", count))
		}
		return nil, err
	}
	s.logger.Info("gcp pubsub stream opened", zap.Int("max_messages", count), zap.Int64("max_bytes", maxBytes),
		zap.Int("max_messages_total", total), zap.Int("streams", streams))
	return st, nil
}

func (s *gcpStreamSubscription) streamEnded(st *gcpOpenStream, err error) {
	st.cancel()
	now := time.Now()
	s.mu.Lock()
	reason := st.closingFor
	delete(s.open, st)
	var backoff time.Duration
	switch reason {
	case "":
		backoff = s.failedLocked(err, st.received || now.Sub(st.openedAt) >= gcpStreamHealthyAfter, now)
	case gcpCloseLimit, gcpCloseRefit:
		s.shrinking--
		fallthrough
	default:
		st.drainTimer.Stop()
		s.notifyLocked()
	}
	s.mu.Unlock()
	if reason == "" {
		s.logFailure(err, backoff)
		return
	}
	s.logger.Info("gcp pubsub stream ended", zap.String("reason", reason), zap.Int("max_messages", st.count),
		zap.Float64("open_ms", float64(now.Sub(st.openedAt).Microseconds())/1000))
}

func (s *gcpStreamSubscription) watch() {
	ticker := time.NewTicker(gcpStreamCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-s.ended:
			return
		}
		now := time.Now()
		var idle []*gcpOpenStream
		s.mu.Lock()
		halfClose := s.checkCloseLocked(now, true)
		for st := range s.open {
			if now.Sub(st.lastSend) >= gcpStreamKeepAlive {
				st.lastSend = now
				idle = append(idle, st)
			}
		}
		s.mu.Unlock()
		if halfClose != nil {
			halfClose()
		}
		for _, st := range idle {
			st.sendMu.Lock()
			if !st.halfClosed {
				st.stream.Send(&pubsubpb.StreamingPullRequest{})
			}
			st.sendMu.Unlock()
		}
	}
}

func (s *gcpStreamSubscription) received(st *gcpOpenStream, received []*pubsubpb.ReceivedMessage) {
	if len(received) == 0 {
		return
	}
	now := time.Now()
	msgs := make([]*gcpStreamMessage, len(received))
	var bytes int64
	for i, r := range received {
		data := r.GetMessage().GetData()
		msgs[i] = &gcpStreamMessage{
			ackID: r.GetAckId(), id: r.GetMessage().GetMessageId(), body: data, size: int64(len(data)),
			readAt: now, leaseEnd: now.Add(s.ackDeadline), stream: st,
		}
		bytes += int64(len(data))
	}

	s.mu.Lock()
	// Pub/Sub can send a message again before its ack deadline, while the
	// first copy is still unsettled here. The handler has the first copy, so
	// the second is not queued: its ack ID is kept with the first and gets
	// the same extensions and the same ack or nack.
	fresh := msgs[:0]
	for _, m := range msgs {
		s.observeLocked(m.size)
		if first, ok := s.unsettled[m.id]; ok {
			first.copies = append(first.copies, m.ackID)
			s.extend = append(s.extend, first)
			bytes -= m.size
			continue
		}
		s.unsettled[m.id] = m
		fresh = append(fresh, m)
	}
	msgs = fresh
	s.extend = append(s.extend, msgs...)
	s.waiting = append(s.waiting, msgs...)
	s.waitingBytes += bytes
	st.bytes += bytes
	st.received = true
	halfClose := s.checkCloseLocked(now, false)
	s.notifyLocked()
	s.mu.Unlock()
	if halfClose != nil {
		halfClose()
	}
	s.wakeSettle()
}

func (s *gcpStreamSubscription) Receive(ctx context.Context) (*Message, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.stopping {
			s.mu.Unlock()
			return nil, errors.New("subscription closed")
		}
		if err := s.err; err != nil {
			s.err = nil
			s.mu.Unlock()
			return nil, fmt.Errorf("streaming pull: %w", err)
		}
		if len(s.waiting) > 0 && len(s.held) < s.maxMessages {
			m := s.waiting[0]
			s.waiting[0] = nil
			s.waiting = s.waiting[1:]
			s.waitingBytes -= m.size
			s.held[m.ackID] = m
			s.heldBytes += m.size
			body := m.body
			m.body = nil
			now := time.Now()
			refresh := now.Sub(m.readAt) > gcpStreamRefreshAfter
			if refresh {
				m.leaseEnd = now.Add(s.ackDeadline)
				s.extend = append(s.extend, m)
			}
			s.mu.Unlock()
			if refresh {
				s.wakeSettle()
			}
			return &Message{
				QueueMessage: &gcpStreamAcker{s: s, m: m},
				LoggableID:   m.id,
				ID:           m.id,
				Body:         body,
			}, nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *gcpStreamSubscription) stopReceiving() {
	s.stopOnce.Do(func() {
		start := time.Now()
		s.mu.Lock()
		s.stopping = true
		halfClose := s.closeAllLocked(gcpCloseStop, start)
		s.stopOpens()
		s.notifyLocked()
		s.mu.Unlock()
		halfClose()

		go func() {
			<-s.ended
			s.mu.Lock()
			waiting := s.waiting
			s.waiting, s.waitingBytes = nil, 0
			for _, m := range waiting {
				m.gone = true
				delete(s.unsettled, m.id)
			}
			s.nacks = append(s.nacks, waiting...)
			s.mu.Unlock()
			s.wakeSettle()
			s.logger.Info("gcp pubsub receiving stopped", zap.Duration("took", time.Since(start)), zap.Int("nacks_waiting", len(waiting)))
			close(s.drained)
		}()
	})
}

func (s *gcpStreamSubscription) Shutdown(_ context.Context) error {
	s.closeOnce.Do(func() {
		start := time.Now()
		s.stopReceiving()
		<-s.drained

		s.mu.Lock()
		unsettled := len(s.held)
		for _, m := range s.held {
			m.gone = true
			s.nacks = append(s.nacks, m)
		}
		clear(s.held)
		clear(s.unsettled)
		s.heldBytes = 0
		s.mu.Unlock()

		close(s.closing)
		s.loops.Wait()
		s.logger.Info("gcp pubsub subscription shut down", zap.Int("nacks_unsettled", unsettled), zap.Duration("took", time.Since(start)))
		s.closeErr = s.client.Close()
	})
	return s.closeErr
}

func (s *gcpStreamSubscription) SupportsConcurrency() bool {
	return true
}

type gcpStreamAcker struct {
	s *gcpStreamSubscription
	m *gcpStreamMessage
}

func (a *gcpStreamAcker) Ack()  { a.s.settled(a.m, true) }
func (a *gcpStreamAcker) Nack() { a.s.settled(a.m, false) }
