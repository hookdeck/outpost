package destawskinesis_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/hookdeck/outpost/internal/destregistry/providers/destawskinesis"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/jmespath/go-jmespath"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAWSKinesisPublisher_PartitionKeyTemplate_OrdinaryErrorFallsBackToEventID(t *testing.T) {
	t.Parallel()

	publisher := destawskinesis.NewAWSKinesisPublisher(nil, "my-stream", `join('/', [data.missing])`, false)
	event := models.Event{ID: "evt_1", Topic: "t", Data: json.RawMessage(`{}`)}

	input, err := publisher.Format(context.Background(), &event)
	require.NoError(t, err)
	assert.Equal(t, "evt_1", *input.PartitionKey)
}

// A template gives the key it gives when the whole data is parsed first, in
// both modes, whether or not it reads the data.
func TestAWSKinesisPublisher_PartitionKeyTemplate_SameKeyAsFullParse(t *testing.T) {
	t.Parallel()

	data := `{"user":{"id":"u1","n":7},"items":[{"id":"i0"},{"id":"i1"}],"metadata":"in-data","flag":true,"nothing":null}`
	var parsed map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(data), &parsed))
	envelope := map[string]interface{}{
		"metadata": map[string]interface{}{"event-id": "evt_1", "topic": "t"},
		"data":     parsed,
	}

	tests := []struct {
		metadataInPayload bool
		input             map[string]interface{}
		templates         []string
	}{
		{false, parsed, []string{
			`user.id`, `items[1].id`, `metadata`, `flag`, `user.n`, `nothing`, `missing.path`,
			`not_null(nothing, user.id)`, `join('/', [user.id, items[0].id])`, `to_string(user)`,
			`user.id || 'x'`, `'literal'`, "`1`", `join('-', ['a', 'b'])`,
		}},
		{true, envelope, []string{
			`data.user.id`, `data.items[1].id`, `data.metadata`, `data.flag`, `data.user.n`, `data.nothing`,
			`data.missing.path`, `not_null(data.nothing, data.user.id)`, `join('/', [data.user.id, data.items[0].id])`,
			`to_string(data.user)`, `metadata."event-id"`, `metadata.topic`, `metadata.missing`, `not_null(metadata.missing, 'x')`,
			`join('/', [metadata.topic, data.user.id])`, `join('/', [metadata.topic, metadata."event-id"])`,
			`'literal'`, "`1`", `data`,
		}},
	}
	for _, tt := range tests {
		for _, template := range tt.templates {
			want := "evt_1"
			if got, err := jmespath.Search(template, tt.input); err == nil && got != nil && got != "" {
				want = fmt.Sprintf("%v", got)
			}

			publisher := destawskinesis.NewAWSKinesisPublisher(nil, "my-stream", template, tt.metadataInPayload)
			event := models.Event{ID: "evt_1", Topic: "t", Data: json.RawMessage(data)}
			record, err := publisher.Format(context.Background(), &event)
			require.NoError(t, err, template)
			assert.Equal(t, want, *record.PartitionKey, "%s (metadata_in_payload=%v)", template, tt.metadataInPayload)
		}
	}
}
