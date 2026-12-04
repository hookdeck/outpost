package destkafka_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destkafka"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allocPayload is about 900 KB of nested JSON, under the 1 MB record limit of
// Kafka producers, with customer.id at the end.
func allocPayload() json.RawMessage {
	var sb strings.Builder
	sb.WriteString(`{"items":[`)
	for i := 0; sb.Len() < 900<<10; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"id":"i%d","a":%d,"b":true,"c":{"d":"e","f":%d}}`, i, i, i)
	}
	sb.WriteString(`],"customer":{"id":"cus_123"}}`)
	return json.RawMessage(sb.String())
}

func newTemplatePublisher(t *testing.T, addr, template string) destregistry.Publisher {
	t.Helper()
	provider, err := destkafka.New(testutil.Registry.MetadataLoader(), nil)
	require.NoError(t, err)
	config := map[string]string{
		"brokers":        addr,
		"topic":          fakeTopic,
		"sasl_mechanism": "plain",
	}
	if template != "" {
		config["partition_key_template"] = template
	}
	destination := testutil.DestinationFactory.Any(
		testutil.DestinationFactory.WithType("kafka"),
		testutil.DestinationFactory.WithConfig(config),
		testutil.DestinationFactory.WithCredentials(map[string]string{"username": "user", "password": "pass"}),
	)
	publisher, err := provider.CreatePublisher(context.Background(), &destination)
	require.NoError(t, err)
	t.Cleanup(func() { _ = publisher.Close() })
	return publisher
}

// publishAllocs is the bytes allocated per Publish of the payload. Errors are
// checked outside the benchmark: a failing Fatal inside would read as zero
// allocations.
func publishAllocs(t *testing.T, template string) (int64, int) {
	t.Helper()
	broker := startFakeBroker(t)
	publisher := newTemplatePublisher(t, broker.addr, template)
	data := allocPayload()
	event := testutil.EventFactory.Any(testutil.EventFactory.WithData(data))

	publish := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := publisher.Publish(ctx, &event)
		return err
	}
	require.NoError(t, publish())
	var publishErr error
	got := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := publish(); err != nil {
				publishErr = err
			}
		}
	}).AllocedBytesPerOp()
	require.NoError(t, publishErr)
	return got, len(data)
}

// The guard tests are not parallel: allocation counts would include other
// tests' garbage. The producer copies the record into its batch, so a publish
// costs about the payload size however the key is chosen; parsing the data
// adds many times that.

func TestPublish_NoTemplateDoesNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := publishAllocs(t, "")
	limit := int64(3 * size)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Publish parses the event data without a partition key template")
}

func TestPublish_MetadataTemplateDoesNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := publishAllocs(t, `metadata."event-id"`)
	limit := int64(3 * size)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Publish parses the event data for a template that does not read it")
}

func TestPublish_DataTemplateDoesNotParseWholeData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := publishAllocs(t, `data.customer.id`)
	limit := int64(3 * size)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Publish parses the whole event data to read one field")
}
