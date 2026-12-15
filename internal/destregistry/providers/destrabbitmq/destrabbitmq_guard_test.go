package destrabbitmq_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry/providers/destrabbitmq"
	"github.com/hookdeck/outpost/internal/netguard"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listenCounting accepts and drops connections, counting them.
func listenCounting(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			c.Close()
		}
	}()
	return ln.Addr().String(), &accepted
}

func publishThroughGuard(t *testing.T, guard *netguard.Guard, serverURL string) error {
	t.Helper()
	provider, err := destrabbitmq.New(testutil.Registry.MetadataLoader(), nil, destrabbitmq.WithAddressGuard(guard))
	require.NoError(t, err)
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("rabbitmq"),
		testutil.DestinationFactory.WithConfig(map[string]string{
			"server_url": serverURL,
			"exchange":   "test-exchange",
			"tls":        "false",
		}),
		testutil.DestinationFactory.WithCredentials(map[string]string{"username": "guest", "password": "guest"}),
	)
	publisher, err := provider.CreatePublisher(context.Background(), &destination)
	require.NoError(t, err)
	t.Cleanup(func() { publisher.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	event := testutil.EventFactory.Any()
	_, err = publisher.Publish(ctx, &event)
	return err
}

func TestRabbitMQPublisher_AddressGuard(t *testing.T) {
	t.Parallel()

	t.Run("refuses a private address without connecting", func(t *testing.T) {
		t.Parallel()
		addr, accepted := listenCounting(t)
		require.Error(t, publishThroughGuard(t, &netguard.Guard{}, addr))
		assert.Zero(t, accepted.Load())
	})

	t.Run("connects to an allowlisted address", func(t *testing.T) {
		t.Parallel()
		addr, accepted := listenCounting(t)
		allowlist, err := netguard.ParseAllowlist([]string{"localhost"})
		require.NoError(t, err)
		require.Error(t, publishThroughGuard(t, &netguard.Guard{Allowlist: allowlist}, addr))
		assert.NotZero(t, accepted.Load())
	})
}
