package mqs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"gocloud.dev/pubsub"
	_ "gocloud.dev/pubsub/mempubsub"
)

type QueueConfig struct {
	AWSSQS          *AWSSQSConfig
	AzureServiceBus *AzureServiceBusConfig
	GCPPubSub       *GCPPubSubConfig
	RabbitMQ        *RabbitMQConfig
	NATS            *NATSConfig
	InMemory        *InMemoryConfig // mainly for testing purposes

	VisibilityTimeout time.Duration
}

type InMemoryConfig struct {
	Name string
}

type Queue interface {
	Init(ctx context.Context) (func(), error)
	Publish(ctx context.Context, msg IncomingMessage) error
	Subscribe(ctx context.Context, opts ...SubscribeOption) (Subscription, error)
}

type Subscription interface {
	Receive(ctx context.Context) (*Message, error)
	Shutdown(ctx context.Context) error
}

// ConcurrentSubscription indicates a subscription that manages its own concurrency
// internally (e.g. via SDK flow control). When true, the consumer should skip its
// own semaphore-based concurrency limiting.
type ConcurrentSubscription interface {
	SupportsConcurrency() bool
}

// SubscribeOption configures subscription behavior.
type SubscribeOption func(*SubscribeOptions)

// SubscribeOptions holds options for Subscribe.
type SubscribeOptions struct {
	Concurrency int
	MaxBytes    int64
	Logger      *zap.Logger
}

// WithConcurrency sets the max in-flight messages for the subscription.
func WithConcurrency(n int) SubscribeOption {
	return func(o *SubscribeOptions) { o.Concurrency = n }
}

// WithMaxBytes tells the subscription that its consumer stops receiving once
// it holds n bytes of message bodies. GCP Pub/Sub then stops pulling messages
// the consumer is not taking; the other queues ignore it. 0 means no limit.
func WithMaxBytes(n int64) SubscribeOption {
	return func(o *SubscribeOptions) { o.MaxBytes = n }
}

// WithLogger sets the logger for the subscription's debug and shutdown logs.
func WithLogger(l *zap.Logger) SubscribeOption {
	return func(o *SubscribeOptions) { o.Logger = l }
}

// ApplySubscribeOptions applies all options and returns the result.
func ApplySubscribeOptions(opts []SubscribeOption) SubscribeOptions {
	var o SubscribeOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

type QueueMessage interface {
	Ack()
	Nack()
}

type IncomingMessage interface {
	ToMessage() (*Message, error)
	FromMessage(msg *Message) error
}

type Message struct {
	QueueMessage
	LoggableID string
	// ID is the broker's message ID, stable across redeliveries. Empty when
	// the message has none.
	ID   string
	Body []byte

	settled atomic.Bool
}

// Ack, Nack and Reject settle the message. Only the first call reaches the
// broker: the gocloud client panics when a message is settled twice.
func (m *Message) Ack() {
	if m.settled.CompareAndSwap(false, true) {
		m.QueueMessage.Ack()
	}
}

func (m *Message) Nack() {
	if m.settled.CompareAndSwap(false, true) {
		m.QueueMessage.Nack()
	}
}

// Settled reports whether Ack, Nack or Reject was called on the message.
func (m *Message) Settled() bool {
	return m.settled.Load()
}

// Rejecter is implemented by queue messages whose broker can stop redelivering
// a message in a way its owner can see.
type Rejecter interface {
	Reject()
}

// Reject stops the broker from redelivering the message. RabbitMQ nacks
// without requeue, which dead-letters the message if the queue has a
// dead-letter exchange and discards it otherwise. Azure Service Bus
// dead-letters it. Other brokers have no such option, so the message is
// nacked and their own redelivery policy applies.
func (m *Message) Reject() {
	if !m.settled.CompareAndSwap(false, true) {
		return
	}
	if r, ok := m.QueueMessage.(Rejecter); ok {
		r.Reject()
		return
	}
	m.QueueMessage.Nack()
}

// Rejectable reports whether Reject stops redelivery.
func (m *Message) Rejectable() bool {
	_, ok := m.QueueMessage.(Rejecter)
	return ok
}

func NewQueue(config *QueueConfig) Queue {
	if config == nil {
		return NewInMemoryQueue(nil)
	}
	if config.AWSSQS != nil {
		return NewAWSQueue(config.AWSSQS)
	} else if config.AzureServiceBus != nil {
		return NewAzureServiceBusQueue(config.AzureServiceBus)
	} else if config.GCPPubSub != nil {
		return NewGCPPubSubQueue(config.GCPPubSub, config.VisibilityTimeout)
	} else if config.RabbitMQ != nil {
		return NewRabbitMQQueue(config.RabbitMQ)
	} else if config.NATS != nil {
		return NewNATSQueue(config.NATS)
	} else {
		return NewInMemoryQueue(config.InMemory)
	}
}

// ============================== Unimplemented Queue ==============================

type UnimplementedQueue struct{}

var _ Queue = &UnimplementedQueue{}

func (q *UnimplementedQueue) Init(ctx context.Context) (func(), error) {
	return nil, errors.New("unimplemented")
}

func (q *UnimplementedQueue) Publish(ctx context.Context, msg IncomingMessage) error {
	return errors.New("unimplemented")
}

func (q *UnimplementedQueue) Subscribe(ctx context.Context, opts ...SubscribeOption) (Subscription, error) {
	return nil, errors.New("unimplemented")
}

// ============================== In-memory Queue ==============================

type InMemoryQueue struct {
	base      *wrappedBaseQueue
	topicName string
	topic     *pubsub.Topic
}

var _ Queue = &InMemoryQueue{}

func (q *InMemoryQueue) Init(ctx context.Context) (func(), error) {
	topic, err := pubsub.OpenTopic(ctx, q.topicName)
	if err != nil {
		return nil, err
	}
	q.topic = topic
	return func() { topic.Shutdown(ctx) }, nil
}

func (q *InMemoryQueue) Publish(ctx context.Context, incomingMessage IncomingMessage) error {
	return q.base.Publish(ctx, q.topic, incomingMessage, nil)
}

func (q *InMemoryQueue) Subscribe(ctx context.Context, opts ...SubscribeOption) (Subscription, error) {
	subscription, err := pubsub.OpenSubscription(ctx, q.topicName)
	if err != nil {
		return nil, err
	}
	return q.base.Subscribe(ctx, subscription)
}

func NewInMemoryQueue(config *InMemoryConfig) *InMemoryQueue {
	name := ""
	if config != nil {
		name = config.Name
	}
	return &InMemoryQueue{
		base:      newWrappedBaseQueue(),
		topicName: "mem://queue" + name,
	}
}

// ============================== GoCloud PubSub Wrapper ==============================

type WrappedSubscription struct {
	subscription *pubsub.Subscription
}

var _ Subscription = &WrappedSubscription{}

func (s *WrappedSubscription) Receive(ctx context.Context) (*Message, error) {
	msg, err := s.subscription.Receive(ctx)
	if err != nil {
		return nil, err
	}
	return &Message{
		QueueMessage: msg,
		LoggableID:   msg.LoggableID,
		ID:           msg.LoggableID,
		Body:         msg.Body,
	}, nil
}

func (s *WrappedSubscription) Shutdown(ctx context.Context) error {
	return s.subscription.Shutdown(ctx)
}

func wrappedSubscription(subscription *pubsub.Subscription) (Subscription, error) {
	return &WrappedSubscription{subscription: subscription}, nil
}

// ============================== Base Queue Impl ==============================

type wrappedBaseQueue struct {
	once   *sync.Once
	tracer trace.Tracer
}

func newWrappedBaseQueue() *wrappedBaseQueue {
	var once sync.Once
	return &wrappedBaseQueue{once: &once}
}

func (q *wrappedBaseQueue) initTracer() {
	q.tracer = otel.GetTracerProvider().Tracer("github.com/hookdeck/outpost/internal/mqs")
}

func (q *wrappedBaseQueue) Publish(ctx context.Context, topic *pubsub.Topic, incomingMessage IncomingMessage, metadata map[string]string) error {
	q.once.Do(q.initTracer)
	ctx, span := q.tracer.Start(ctx, "Queue.Publish")
	defer span.End()

	msg, err := incomingMessage.ToMessage()
	if err != nil {
		span.RecordError(err)
		return err
	}
	err = topic.Send(ctx, &pubsub.Message{Body: msg.Body, Metadata: metadata})
	if err != nil {
		span.RecordError(err)
		return err
	}
	return err
}

func (q *wrappedBaseQueue) Subscribe(ctx context.Context, subscription *pubsub.Subscription) (Subscription, error) {
	return wrappedSubscription(subscription)
}
