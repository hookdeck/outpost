package mqs

import (
	"context"
	"time"

	nativepubsub "cloud.google.com/go/pubsub"
	"google.golang.org/api/option"
)

func ForceCloseRabbitMQConnection(q Queue) error {
	rq := q.(*RabbitMQQueue)
	rq.mu.Lock()
	conn := rq.conn
	rq.mu.Unlock()
	if conn == nil {
		return nil
	}
	return conn.Close()
}

func RabbitMQConnectionClosed(q Queue) bool {
	return q.(*RabbitMQQueue).connectionLost()
}

func AWSQueueURL(q Queue) string {
	aq := q.(*AWSQueue)
	aq.mu.Lock()
	defer aq.mu.Unlock()
	return aq.sqsQueueURL
}

func GCPPubSubCleanupFns(q Queue) int {
	gq := q.(*GCPPubSubQueue)
	gq.mu.Lock()
	defer gq.mu.Unlock()
	return len(gq.cleanupFns)
}

func GCPReceiveSettings(q Queue, opts ...SubscribeOption) nativepubsub.ReceiveSettings {
	var rs nativepubsub.ReceiveSettings
	q.(*GCPPubSubQueue).configureReceive(&rs, ApplySubscribeOptions(opts))
	return rs
}

// GCPSubscribe subscribes with extra client options, e.g. a test server.
func GCPSubscribe(ctx context.Context, q Queue, clientOpts []option.ClientOption, opts ...SubscribeOption) (Subscription, error) {
	return q.(*GCPPubSubQueue).subscribe(ctx, ApplySubscribeOptions(opts), clientOpts...)
}

func IsGCPStream(sub Subscription) bool {
	_, ok := sub.(*gcpStreamSubscription)
	return ok
}

type (
	GCPStreamClient = gcpStreamClient
	GCPStream       = gcpStream
)

const (
	GCPStreamDrainTimeout = gcpStreamDrainTimeout
	GCPStreamKeepAlive    = gcpStreamKeepAlive
	GCPStreamResizeAfter  = gcpStreamResizeAfter
	GCPStreamCheckEvery   = gcpStreamCheckEvery
	GCPStreamBackoffMin   = gcpStreamBackoffMin
	GCPStreamGrowHoldoff  = gcpStreamGrowHoldoff
	GCPMaxMessageBytes    = gcpMaxMessageBytes
	GCPSettleTimeout      = gcpSettleTimeout
)

// GCPStreamSubscribe starts the byte-limited subscription on the given client.
func GCPStreamSubscribe(ctx context.Context, client GCPStreamClient, visibilityTimeout time.Duration, opts ...SubscribeOption) Subscription {
	return startGCPStreamSubscription(ctx, client, "test-project", "test-sub", ApplySubscribeOptions(opts), visibilityTimeout)
}

// GCPStreamUnsettled returns how many messages the subscription has read and
// not settled, and their body bytes.
func GCPStreamUnsettled(sub Subscription) (int, int64) {
	s := sub.(*gcpStreamSubscription)
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held) + len(s.waiting), s.heldBytes + s.waitingBytes
}
