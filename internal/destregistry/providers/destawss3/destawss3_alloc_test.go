package destawss3_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawss3"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allocPayload is about 1 MB of nested JSON, with customer.id at the end.
func allocPayload() json.RawMessage {
	var sb strings.Builder
	sb.WriteString(`{"items":[`)
	for i := 0; sb.Len() < 1<<20; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"id":"i%d","a":%d,"b":true,"c":{"d":"e","f":%d}}`, i, i, i)
	}
	sb.WriteString(`],"customer":{"id":"cus_123"}}`)
	return json.RawMessage(sb.String())
}

// formatAllocs is the bytes allocated per Format of the payload. Errors are
// checked outside the benchmark: a failing Fatal inside would read as zero
// allocations.
func formatAllocs(t *testing.T, template string) (int64, int) {
	t.Helper()
	publisher := destawss3.NewAWSS3Publisher(destregistry.NewBasePublisher(), nil, "my-bucket", template, "STANDARD")
	data := allocPayload()
	event := models.Event{ID: "evt_1", Topic: "t", Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), Data: data}

	input, err := publisher.Format(context.Background(), &event)
	require.NoError(t, err)
	require.NotEmpty(t, *input.Key)
	var formatErr error
	got := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := publisher.Format(context.Background(), &event); err != nil {
				formatErr = err
			}
		}
	}).AllocedBytesPerOp()
	require.NoError(t, formatErr)
	return got, len(data)
}

// The guard tests are not parallel: allocation counts would include other
// tests' garbage.

func TestFormat_DefaultKeyDoesNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := formatAllocs(t, `join('', [time.rfc3339_nano, '_', metadata."event-id", '.json'])`)
	limit := int64(size / 8)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Format parses the event data for a key that does not read it")
}

func TestFormat_DataKeyDoesNotParseWholeData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := formatAllocs(t, `join('/', [data.customer.id, metadata."event-id"])`)
	limit := int64(size / 8)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Format parses the whole event data to read one field")
}
