package consumer

import (
	"context"
	"sync"

	"github.com/hookdeck/outpost/internal/mqs"
)

// byteBudget tracks the body bytes of messages received and not yet settled.
// wait and hold are called by the receive loop only; release may run on any
// goroutine.
type byteBudget struct {
	limit int64
	freed chan struct{}

	mu   sync.Mutex
	held int64
}

func newByteBudget(limit int64) *byteBudget {
	if limit <= 0 {
		return nil
	}
	return &byteBudget{limit: limit, freed: make(chan struct{}, 1)}
}

func (b *byteBudget) wait(ctx context.Context) error {
	if b == nil {
		return nil
	}
	for {
		b.mu.Lock()
		room := b.held < b.limit
		b.mu.Unlock()
		if room {
			return nil
		}
		select {
		case <-b.freed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (b *byteBudget) hold(msg *mqs.Message) (release func()) {
	if b == nil {
		return func() {}
	}
	size := int64(len(msg.Body))
	b.mu.Lock()
	b.held += size
	b.mu.Unlock()

	release = sync.OnceFunc(func() {
		b.mu.Lock()
		b.held -= size
		b.mu.Unlock()
		select {
		case b.freed <- struct{}{}:
		default:
		}
	})
	held := &heldMessage{QueueMessage: msg.QueueMessage, release: release}
	if _, ok := msg.QueueMessage.(mqs.Rejecter); ok {
		msg.QueueMessage = rejectableHeldMessage{held}
	} else {
		msg.QueueMessage = held
	}
	return release
}

type heldMessage struct {
	mqs.QueueMessage
	release func()
}

func (m *heldMessage) Ack() {
	defer m.release()
	m.QueueMessage.Ack()
}

func (m *heldMessage) Nack() {
	defer m.release()
	m.QueueMessage.Nack()
}

type rejectableHeldMessage struct {
	*heldMessage
}

var _ mqs.Rejecter = rejectableHeldMessage{}

func (m rejectableHeldMessage) Reject() {
	defer m.release()
	m.QueueMessage.(mqs.Rejecter).Reject()
}
