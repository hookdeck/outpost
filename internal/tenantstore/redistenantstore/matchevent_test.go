package redistenantstore_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/tenantstore/driver"
	"github.com/hookdeck/outpost/internal/tenantstore/redistenantstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const matchTenantID = "tenant_match"

// nestedMatchEvent builds an event whose data is about size bytes of many
// small nested objects, plus a few top-level fields to filter on.
func nestedMatchEvent(size int) models.Event {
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
		TenantID: matchTenantID,
		Topic:    "user.created",
		Time:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Metadata: models.Metadata{"env": "prod", "source": "api"},
		Data:     models.Data(sb.String()),
	}
}

func newMatchStore(t *testing.T, dests []models.Destination) driver.TenantStore {
	t.Helper()
	ctx := context.Background()
	s := redistenantstore.New(miniredisFactory(t), redistenantstore.WithSecret("test-secret"))
	require.NoError(t, s.UpsertTenant(ctx, models.Tenant{ID: matchTenantID}))
	for _, d := range dests {
		d.TenantID = matchTenantID
		if d.Type == "" {
			d.Type = "webhook"
		}
		if d.Topics == nil {
			d.Topics = models.Topics{"*"}
		}
		require.NoError(t, s.CreateDestination(ctx, d))
	}
	return s
}

func matchIDs(t *testing.T, s driver.TenantStore, event models.Event) []string {
	t.Helper()
	ids, err := s.MatchEvent(context.Background(), event, true)
	require.NoError(t, err)
	sort.Strings(ids)
	return ids
}

func allocPerOp(s driver.TenantStore, event models.Event) int64 {
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = s.MatchEvent(context.Background(), event, true)
		}
	})
	return res.AllocedBytesPerOp()
}

func TestMatchEvent_FilteredDestinationsParseDataOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}

	event := nestedMatchEvent(1 << 20)
	payload := int64(len(event.Data))
	s := newMatchStore(t, []models.Destination{
		{ID: "d1", Filter: models.Filter{"data": map[string]any{"status": "ok"}}},
		{ID: "d2", Filter: models.Filter{"data": map[string]any{"region": "eu", "count": map[string]any{"$gt": 5.0}}}},
		{ID: "d3", Filter: models.Filter{"data": map[string]any{"customer": map[string]any{"tier": "gold"}}}},
		{ID: "d4", Filter: models.Filter{"data": map[string]any{"customer": map[string]any{"plan": map[string]any{"name": "pro"}}}}},
		{ID: "d5", Filter: models.Filter{"data": map[string]any{"status": "failed"}}},
	})
	require.Equal(t, []string{"d1", "d2", "d3", "d4"}, matchIDs(t, s, event))

	perOp := allocPerOp(s, event)
	t.Logf("payload=%d bytes, %d bytes/op (%.1fx)", payload, perOp, float64(perOp)/float64(payload))
	assert.Less(t, perOp, 22*payload, "event data should be parsed once per MatchEvent, not once per destination")
}

func TestMatchEvent_UnfilteredDestinationsDoNotParseData(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}

	event := nestedMatchEvent(1 << 20)
	payload := int64(len(event.Data))
	s := newMatchStore(t, []models.Destination{
		{ID: "d1"}, {ID: "d2"}, {ID: "d3"}, {ID: "d4"}, {ID: "d5"},
	})
	require.Equal(t, []string{"d1", "d2", "d3", "d4", "d5"}, matchIDs(t, s, event))

	perOp := allocPerOp(s, event)
	t.Logf("payload=%d bytes, %d bytes/op (%.3fx)", payload, perOp, float64(perOp)/float64(payload))
	assert.Less(t, perOp, payload/20, "no filters: event data must not be parsed")
}

func TestMatchEvent_EqualsPerDestinationMatch(t *testing.T) {
	event := nestedMatchEvent(4 << 10)
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)

	f := func(m map[string]any) models.Filter { return models.Filter(m) }
	dests := []models.Destination{
		{ID: "nofilter"},
		{ID: "data-match", Filter: f(map[string]any{"data": map[string]any{"status": "ok"}})},
		{ID: "data-miss", Filter: f(map[string]any{"data": map[string]any{"status": "failed"}})},
		{ID: "nested", Filter: f(map[string]any{"data": map[string]any{"customer": map[string]any{"plan": map[string]any{"name": "pro"}}}})},
		{ID: "id", Filter: f(map[string]any{"id": "evt_1"})},
		{ID: "id-miss", Filter: f(map[string]any{"id": "evt_2"})},
		{ID: "topic", Filter: f(map[string]any{"topic": "user.created"})},
		{ID: "metadata", Filter: f(map[string]any{"metadata": map[string]any{"env": "prod"}})},
		{ID: "metadata-miss", Filter: f(map[string]any{"metadata": map[string]any{"env": "dev"}})},
		{ID: "or", Filter: f(map[string]any{"$or": []any{
			map[string]any{"data": map[string]any{"status": "failed"}},
			map[string]any{"data": map[string]any{"region": "eu"}},
		}})},
		{ID: "exist", Filter: f(map[string]any{"data": map[string]any{"customer": map[string]any{"tier": map[string]any{"$exist": true}}}})},
		{ID: "exist-false", Filter: f(map[string]any{"data": map[string]any{"missing": map[string]any{"$exist": false}}})},
		{ID: "in", Filter: f(map[string]any{"data": map[string]any{"region": map[string]any{"$in": []any{"us", "eu"}}}})},
		{ID: "not", Filter: f(map[string]any{"data": map[string]any{"status": map[string]any{"$not": "ok"}}})},
		{ID: "topic-miss", Topics: models.Topics{"order.created"}},
		{ID: "topic-miss-filtered", Topics: models.Topics{"order.created"}, Filter: f(map[string]any{"data": map[string]any{"status": "ok"}})},
		{ID: "disabled", DisabledAt: &past, Filter: f(map[string]any{"data": map[string]any{"status": "ok"}})},
		{ID: "expired", ExpiresAt: &past},
		{ID: "not-expired", ExpiresAt: &future, Filter: f(map[string]any{"data": map[string]any{"status": "ok"}})},
	}
	s := newMatchStore(t, dests)

	var want []string
	for _, d := range dests {
		d.Type, d.TenantID = "webhook", matchTenantID
		if d.Topics == nil {
			d.Topics = models.Topics{"*"}
		}
		if d.MatchEvent(event, true) {
			want = append(want, d.ID)
		}
	}
	sort.Strings(want)

	got := matchIDs(t, s, event)
	assert.Equal(t, want, got)
	assert.Contains(t, got, "data-match")
	assert.NotContains(t, got, "data-miss")
	assert.Contains(t, got, "or")
	assert.Contains(t, got, "exist-false")
	assert.NotContains(t, got, "disabled")
}
