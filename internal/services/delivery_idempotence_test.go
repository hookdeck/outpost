package services_test

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hookdeck/outpost/internal/config"
	"github.com/hookdeck/outpost/internal/idempotence"
	"github.com/hookdeck/outpost/internal/services"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
)

func TestDeliveryClaimTimeout_OutlastsDelivery(t *testing.T) {
	t.Parallel()

	for _, seconds := range []int{0, 5, 10, 60} {
		cfg := &config.Config{DeliveryTimeoutSeconds: seconds}
		deliveryTimeout := time.Duration(seconds) * time.Second
		assert.Greater(t, services.DeliveryClaimTimeout(cfg), deliveryTimeout, "delivery timeout %s", deliveryTimeout)
	}
}

// A duplicate task that arrives while a slow delivery is in flight must not be
// delivered again, however long the delivery takes within the delivery timeout.
func TestDeliveryClaimTimeout_DuplicateDuringSlowDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{DeliveryTimeoutSeconds: 10}
		_, _, client := testutil.NewSynctestRedis(t)
		i := idempotence.New(client, idempotence.WithTimeout(services.DeliveryClaimTimeout(cfg)))
		ctx := context.Background()

		var runs atomic.Int64
		deliver := func(context.Context) error {
			runs.Add(1)
			time.Sleep(8 * time.Second)
			return nil
		}

		errchan := make(chan error, 1)
		go func() {
			errchan <- i.Exec(ctx, "evt", deliver)
		}()

		// The duplicate arrives 1s into the delivery.
		time.Sleep(time.Second)
		assert.NoError(t, i.Exec(ctx, "evt", deliver))
		assert.NoError(t, <-errchan)
		assert.EqualValues(t, 1, runs.Load(), "should deliver once")
	})
}
