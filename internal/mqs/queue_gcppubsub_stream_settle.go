package mqs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/apiv1/pubsubpb"
	"go.uber.org/zap"
)

func (s *gcpStreamSubscription) leaseLoop() {
	defer s.loops.Done()
	ticker := time.NewTicker(s.ackDeadline / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-s.closing:
			return
		}
		now := time.Now()
		extended := 0
		s.mu.Lock()
		for _, m := range s.waiting {
			if m.leaseEnd.Sub(now) < s.ackDeadline*2/3 {
				m.leaseEnd = now.Add(s.ackDeadline)
				s.extend = append(s.extend, m)
				extended++
			}
		}
		expired := 0
		for _, m := range s.held {
			if now.After(m.leaseEnd) {
				s.releaseLocked(m)
				expired++
			}
		}
		s.mu.Unlock()
		if extended > 0 {
			s.wakeSettle()
		}
		if extended > 0 || expired > 0 {
			s.logger.Debug("gcp pubsub leases", zap.Int("extended_waiting", extended), zap.Int("expired_unsettled", expired))
		}
	}
}

func (s *gcpStreamSubscription) releaseLocked(m *gcpStreamMessage) {
	if _, ok := s.held[m.ackID]; !ok {
		return
	}
	delete(s.held, m.ackID)
	if s.unsettled[m.id] == m {
		delete(s.unsettled, m.id)
	}
	s.heldBytes -= m.size
	m.stream.bytes -= m.size
	m.gone = true
	s.notifyLocked()
}

func (s *gcpStreamSubscription) settled(m *gcpStreamMessage, ack bool) {
	s.mu.Lock()
	s.releaseLocked(m)
	if ack {
		s.acks = append(s.acks, m)
	} else {
		s.nacks = append(s.nacks, m)
	}
	s.mu.Unlock()
	s.wakeSettle()
}

func (s *gcpStreamSubscription) wakeSettle() {
	select {
	case s.settle <- struct{}{}:
	default:
	}
}

func (s *gcpStreamSubscription) settleLoop() {
	defer s.loops.Done()
	for {
		select {
		case <-s.settle:
			s.flushSettled()
		case <-s.closing:
			s.flushSettled()
			return
		}
	}
}

func (s *gcpStreamSubscription) flushSettled() {
	s.mu.Lock()
	extend := slices.DeleteFunc(s.extend, func(m *gcpStreamMessage) bool { return m.gone })
	acks, nacks := s.acks, s.nacks
	s.extend, s.acks, s.nacks = nil, nil, nil
	extendIDs, ackIDs, nackIDs := gcpAckIDs(extend), gcpAckIDs(acks), gcpAckIDs(nacks)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), gcpSettleTimeout)
	defer cancel()
	var wg sync.WaitGroup
	if len(extend) > 0 {
		wg.Go(func() {
			if err := s.modifyAckDeadline(ctx, extendIDs, s.ackDeadline); err != nil {
				s.logger.Warn("gcp pubsub: setting the ack deadline failed, retrying", zap.Int("count", len(extend)), zap.Error(err))
				s.mu.Lock()
				s.extend = append(s.extend, extend...)
				s.mu.Unlock()
				time.AfterFunc(gcpSettleRetry, s.wakeSettle)
			}
		})
	}
	if len(acks) > 0 {
		wg.Go(func() {
			for len(ackIDs) > 0 {
				n := min(len(ackIDs), gcpSettleBatch)
				if err := s.client.Acknowledge(ctx, &pubsubpb.AcknowledgeRequest{Subscription: s.subName, AckIds: ackIDs[:n]}); err != nil {
					s.logger.Warn("gcp pubsub: ack failed, the messages are redelivered at the end of their ack deadline", zap.Int("count", n), zap.Error(err))
				}
				ackIDs = ackIDs[n:]
			}
		})
	}
	// Nacks go last: a deadline change that lands after a nack takes the
	// message back.
	wg.Wait()
	if len(nacks) > 0 {
		nackCtx, cancelNacks := context.WithTimeout(context.Background(), gcpSettleTimeout)
		defer cancelNacks()
		if err := s.modifyAckDeadline(nackCtx, nackIDs, 0); err != nil {
			s.logger.Warn("gcp pubsub: nack failed, the messages return at the end of their ack deadline", zap.Int("count", len(nacks)), zap.Error(err))
		}
	}
}

func (s *gcpStreamSubscription) modifyAckDeadline(ctx context.Context, ackIDs []string, deadline time.Duration) error {
	var errs error
	for len(ackIDs) > 0 {
		n := min(len(ackIDs), gcpSettleBatch)
		err := s.client.ModifyAckDeadline(ctx, &pubsubpb.ModifyAckDeadlineRequest{
			Subscription:       s.subName,
			AckIds:             ackIDs[:n],
			AckDeadlineSeconds: int32(deadline / time.Second),
		})
		if err != nil {
			errs = errors.Join(errs, err)
		}
		ackIDs = ackIDs[n:]
	}
	return errs
}

func gcpAckIDs(msgs []*gcpStreamMessage) []string {
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ackID)
		ids = append(ids, m.copies...)
	}
	return ids
}
