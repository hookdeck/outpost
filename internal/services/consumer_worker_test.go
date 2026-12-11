package services_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/hookdeck/outpost/internal/config"
	"github.com/hookdeck/outpost/internal/mqs"
	"github.com/hookdeck/outpost/internal/services"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each consumer worker subscribes with its own queue's byte limit, and with
// none when the limit is off.
func TestSupervisedConsumerWorker_MaxBytes(t *testing.T) {
	const (
		publishBytes  = 1 << 20
		deliveryBytes = 2 << 20
		logBytes      = 3 << 20
	)
	cases := []struct {
		key string
		on  int64
	}{
		{key: config.SupervisorWorkerPublishMQ, on: publishBytes},
		{key: config.SupervisorWorkerDeliveryMQ, on: deliveryBytes},
		{key: config.SupervisorWorkerLogMQ, on: logBytes},
	}
	for _, tc := range cases {
		for _, restart := range []bool{false, true} {
			for _, limits := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/restart=%t/limits=%t", tc.key, restart, limits), func(t *testing.T) {
					cfg := supervisorConfig()
					if restart {
						cfg = supervisorConfig(tc.key)
					}
					want := int64(0)
					if limits {
						cfg.PublishMaxConcurrencyBytes = publishBytes
						cfg.DeliveryMaxConcurrencyBytes = deliveryBytes
						cfg.LogMaxConcurrencyBytes = logBytes
						want = tc.on
					}

					errSubscribe := errors.New("subscribe")
					var got mqs.SubscribeOptions
					subscribe := func(ctx context.Context, opts ...mqs.SubscribeOption) (mqs.Subscription, error) {
						got = mqs.ApplySubscribeOptions(opts)
						return nil, errSubscribe
					}

					w, _ := services.NewSupervisedConsumerWorker(cfg, tc.key, tc.key+"-consumer",
						subscribe, handlerFunc(nil), 7, testutil.CreateTestLogger(t))
					require.ErrorIs(t, w.Run(context.Background()), errSubscribe)

					assert.Equal(t, 7, got.Concurrency)
					assert.Equal(t, want, got.MaxBytes)
				})
			}
		}
	}
}

// The byte limit reaches the consumer: with a limit of one byte and a handler
// that leaves its message unsettled, the worker receives one message. With no
// limit it receives both and asks for a third.
func TestSupervisedConsumerWorker_MaxBytesLimitsReceive(t *testing.T) {
	for _, limit := range []int64{0, 1} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := supervisorConfig()
				cfg.DeliveryMaxConcurrencyBytes = limit
				sub := &twoMessageSubscription{}
				subscribe := func(context.Context, ...mqs.SubscribeOption) (mqs.Subscription, error) {
					return sub, nil
				}
				unsettled := handlerFunc(func(context.Context, *mqs.Message) error { return nil })

				w, _ := services.NewSupervisedConsumerWorker(cfg, config.SupervisorWorkerDeliveryMQ, "delivery-consumer",
					subscribe, unsettled, 7, testutil.CreateTestLogger(t))
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					_ = w.Run(ctx)
				}()
				synctest.Wait()

				want := int64(3)
				if limit > 0 {
					want = 1
				}
				assert.Equal(t, want, sub.receives.Load())

				cancel()
				<-done
			})
		})
	}
}

// twoMessageSubscription hands out two one-byte messages, then blocks.
type twoMessageSubscription struct {
	receives atomic.Int64
}

func (s *twoMessageSubscription) Receive(ctx context.Context) (*mqs.Message, error) {
	if s.receives.Add(1) <= 2 {
		return &mqs.Message{QueueMessage: noopSettler{}, Body: []byte("x")}, nil
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *twoMessageSubscription) Shutdown(context.Context) error { return nil }

type noopSettler struct{}

func (noopSettler) Ack()  {}
func (noopSettler) Nack() {}
