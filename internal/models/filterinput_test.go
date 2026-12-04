package models_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func filterInputEvent(size int) models.Event {
	var sb strings.Builder
	sb.WriteString(`{"status":"ok","region":"eu","count":7,"customer":{"tier":"gold","plan":{"name":"pro"}},"items":[`)
	for i := 0; sb.Len() < size; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `{"id":%d,"name":"item-%d","attrs":{"color":"red","dims":{"w":%d,"h":%d}},"tags":["a","b"]}`, i, i, i, i*2)
	}
	sb.WriteString(`]}`)
	return models.Event{
		ID:       "evt_1",
		TenantID: "t1",
		Topic:    "user.created",
		Time:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Metadata: models.Metadata{"env": "prod"},
		Data:     models.Data(sb.String()),
	}
}

func TestFilterInput_SharedAcrossFiltersMatchesMatchFilter(t *testing.T) {
	t.Parallel()

	event := filterInputEvent(2 << 10)
	filters := []models.Filter{
		nil,
		{},
		{"data": map[string]any{"status": "ok"}},
		{"data": map[string]any{"status": "failed"}},
		{"id": "evt_1"},
		{"topic": "user.created"},
		{"metadata": map[string]any{"env": "prod"}},
		{"data": map[string]any{"customer": map[string]any{"plan": map[string]any{"name": "pro"}}}},
		{"data": map[string]any{"customer": map[string]any{"$eq": map[string]any{"tier": "gold", "plan": map[string]any{"name": "pro"}}}}},
		{"data": map[string]any{"region": map[string]any{"$in": []any{"us", "eu"}}}},
		{"data": map[string]any{"region": map[string]any{"$nin": []any{"eu"}}}},
		{"data": map[string]any{"status": map[string]any{"$not": "ok"}}},
		{"$not": map[string]any{"data": map[string]any{"status": "failed"}}},
		{"data": map[string]any{"missing": map[string]any{"$exist": false}}},
		{"data": map[string]any{"status": map[string]any{"$exist": false}}},
		{"data": map[string]any{"count": map[string]any{"$gt": 5.0, "$lte": 7.0}}},
		{"$or": []any{
			map[string]any{"data": map[string]any{"status": "failed"}},
			map[string]any{"data": map[string]any{"region": "eu"}},
		}},
		{"$and": []any{
			map[string]any{"data": map[string]any{"status": "ok"}},
			map[string]any{"metadata": map[string]any{"env": "dev"}},
		}},
	}

	input := models.NewFilterInput(event)
	for round := 0; round < 2; round++ {
		for i, filter := range filters {
			assert.Equal(t, models.MatchFilter(filter, event), input.Match(filter), "round %d filter %d: %v", round, i, filter)
		}
	}
}

func TestFilterInput_EmptyAndInvalidData(t *testing.T) {
	t.Parallel()

	filter := models.Filter{"data": map[string]any{"status": "ok"}}
	for _, data := range []models.Data{nil, models.Data(`{}`), models.Data(`not json`)} {
		event := models.Event{ID: "e", Data: data}
		input := models.NewFilterInput(event)
		assert.Equal(t, models.MatchFilter(filter, event), input.Match(filter))
		assert.False(t, input.Match(filter))
	}
}

func TestFilterInput_ReusedAcrossFiltersParsesDataOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}

	event := filterInputEvent(1 << 20)
	payload := int64(len(event.Data))
	filters := []models.Filter{
		{"data": map[string]any{"status": "ok"}},
		{"data": map[string]any{"region": "eu"}},
		{"data": map[string]any{"customer": map[string]any{"tier": "gold"}}},
		{"data": map[string]any{"status": "failed"}},
	}
	want := []bool{true, true, true, false}
	input := models.NewFilterInput(event)
	for i, f := range filters {
		require.Equal(t, want[i], input.Match(f))
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			in := models.NewFilterInput(event)
			for _, f := range filters {
				in.Match(f)
			}
		}
	})
	perOp := res.AllocedBytesPerOp()
	t.Logf("payload=%d bytes, %d bytes/op (%.1fx)", payload, perOp, float64(perOp)/float64(payload))
	assert.Less(t, perOp, 22*payload, "one parse shared by all filters")
}
