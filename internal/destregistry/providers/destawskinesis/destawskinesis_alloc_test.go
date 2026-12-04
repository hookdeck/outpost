package destawskinesis_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/hookdeck/outpost/internal/destregistry/providers/destawskinesis"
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
func formatAllocs(t *testing.T, template string, metadataInPayload bool) (int64, int) {
	t.Helper()
	publisher := destawskinesis.NewAWSKinesisPublisher(nil, "my-stream", template, metadataInPayload)
	data := allocPayload()
	event := models.Event{ID: "evt_1", Topic: "t", Data: data}

	input, err := publisher.Format(context.Background(), &event)
	require.NoError(t, err)
	require.NotEmpty(t, *input.PartitionKey)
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
// tests' garbage. With the metadata in the payload, Format writes the data
// into an envelope, which costs about its size; without, the data is sent as
// it is. Parsing it adds many times that.

func TestFormat_NoTemplateDoesNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	for _, metadataInPayload := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadata_in_payload=%v", metadataInPayload), func(t *testing.T) {
			got, size := formatAllocs(t, "", metadataInPayload)
			limit := int64(size / 8)
			if metadataInPayload {
				limit = int64(3 * size)
			}
			t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
			assert.Less(t, got, limit, "Format parses the event data without a partition key template")
		})
	}
}

// Without the metadata in the payload the template sees only the data, so a
// metadata template exists only in the envelope mode.
func TestFormat_MetadataTemplateDoesNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	got, size := formatAllocs(t, `metadata."event-id"`, true)
	limit := int64(3 * size)
	t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
	assert.Less(t, got, limit, "Format parses the event data for a template that does not read it")
}

func TestFormat_DataTemplateDoesNotParseWholeData(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	for _, metadataInPayload := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadata_in_payload=%v", metadataInPayload), func(t *testing.T) {
			got, size := formatAllocs(t, `data.customer.id`, metadataInPayload)
			limit := int64(size / 8)
			if metadataInPayload {
				limit = int64(3 * size)
			}
			t.Logf("%d bytes/op for a %d byte payload (%.2fx), limit %d", got, size, float64(got)/float64(size), limit)
			assert.Less(t, got, limit, "Format parses the whole event data to read one field")
		})
	}
}
