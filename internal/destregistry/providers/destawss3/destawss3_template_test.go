package destawss3_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry"
	"github.com/hookdeck/outpost/internal/destregistry/providers/destawss3"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAWSS3Publisher_Publish_TemplateEvaluationErrorMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		template string
		want     string
	}{
		{
			name:     "ordinary evaluation error",
			template: `join('/', ['prefix', metadata.operationId])`,
			want:     "could not format event for delivery",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			publisher := destawss3.NewAWSS3Publisher(destregistry.NewBasePublisher(), nil, "my-bucket", tt.template, "STANDARD")
			event := models.Event{ID: "evt_1", Time: time.Now(), Data: json.RawMessage(`{}`)}

			var delivery *destregistry.Delivery
			var err error
			require.NotPanics(t, func() {
				delivery, err = publisher.Publish(context.Background(), &event)
			})
			require.NotNil(t, delivery)
			assert.Equal(t, "failed", delivery.Status)
			require.Error(t, err)
			assert.Equal(t, tt.want, delivery.Response["error"])
		})
	}
}

// Keys come out as they do when the whole data is parsed first, whether or
// not the template reads the data.
func TestAWSS3Publisher_Format_KeyTemplate(t *testing.T) {
	t.Parallel()

	event := models.Event{
		ID:   "evt_1",
		Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		Data: json.RawMessage(`{"user":{"id":"u1","n":7},"items":[{"id":"i0"},{"id":"i1"}],"flag":true,"nothing":null}`),
	}
	tests := []struct {
		template string
		want     string
	}{
		{`data.user.id`, "u1"},
		{`data.items[1].id`, "i1"},
		{`data.user.n`, "7"},
		{`data.flag`, "true"},
		{`not_null(data.nothing, data.user.id)`, "u1"},
		{`join('/', [time.year, data.user.id, metadata."event-id"])`, "2024/u1/evt_1"},
		{`to_string(data.user)`, `{"id":"u1","n":7}`},
		{`data.user.id || 'x'`, "u1"},
		{`data.missing || 'x'`, "x"},
		{`metadata."event-id"`, "evt_1"},
		{`join('-', [time.year, 'k'])`, "2024-k"},
		{`'literal'`, "literal"},
	}
	for _, tt := range tests {
		publisher := destawss3.NewAWSS3Publisher(destregistry.NewBasePublisher(), nil, "my-bucket", tt.template, "STANDARD")
		input, err := publisher.Format(context.Background(), &event)
		require.NoError(t, err, tt.template)
		assert.Equal(t, tt.want, *input.Key, tt.template)
	}
}
