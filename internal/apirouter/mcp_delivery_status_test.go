package apirouter_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/logstore"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listRecordingLogStore records the attempt lists asked of the log store.
type listRecordingLogStore struct {
	logstore.LogStore
	lists []logstore.ListAttemptRequest
}

func (s *listRecordingLogStore) ListAttempt(ctx context.Context, req logstore.ListAttemptRequest) (logstore.ListAttemptResponse, error) {
	s.lists = append(s.lists, req)
	return s.LogStore.ListAttempt(ctx, req)
}

// seedMCPAttempt records an attempt of the MCP subscription id, at.
func seedMCPAttempt(t *testing.T, h *apiTest, destinationID, attemptID, status, code string, at time.Time) {
	t.Helper()
	e := ef.AnyPointer(ef.WithID("e-"+attemptID), ef.WithTenantID("t1"), ef.WithTopic("user.created"))
	a := attemptForEvent(e,
		af.WithID(attemptID), af.WithDestinationID(destinationID),
		af.WithStatus(status), af.WithCode(code), af.WithTime(at),
	)
	a.ResponseData = map[string]any{"status": 401, "body": `{"error":"Invalid signature"}`}
	require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{{Event: e, Attempt: a}}))
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// blockingLogStore never answers a ListAttempt before the context ends.
type blockingLogStore struct {
	logstore.LogStore
}

func (s *blockingLogStore) ListAttempt(ctx context.Context, _ logstore.ListAttemptRequest) (logstore.ListAttemptResponse, error) {
	<-ctx.Done()
	return logstore.ListAttemptResponse{}, ctx.Err()
}

// refreshStatus subscribes, seeds attempts, renews and returns the raw
// deliveryStatus of the renewal.
func refreshStatus(t *testing.T, h *apiTest, seed func(destinationID string)) map[string]any {
	t.Helper()
	first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
	seed(first.ID)
	resp := postMCP(h, mcpSubscribePath, subscribeParams())
	requireSubscribed(t, resp)
	var body struct {
		DeliveryStatus map[string]any `json:"deliveryStatus"`
	}
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
	require.NotNil(t, body.DeliveryStatus)
	return body.DeliveryStatus
}

func TestMCPSubscribeRefreshDeliveryStatus(t *testing.T) {
	// The attempts are seeded after the subscription is created, so they fall
	// after its CreatedAt, which the handler sets from the real clock.
	base := time.Now().Truncate(time.Second).Add(time.Hour)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).UTC().Format(time.RFC3339) }

	t.Run("a healthy subscription reports lastError null and the last delivery", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusSuccess, "200", at(0))
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusSuccess, "200", at(5))
		})
		assert.Equal(t, true, got["active"])
		assert.Contains(t, got, "lastError")
		assert.Nil(t, got["lastError"])
		assert.Equal(t, stamp(5), got["lastDeliveryAt"])
		assert.NotContains(t, got, "failedSince")
	})

	tests := []struct {
		name      string
		code      string
		wantError string
	}{
		{"latest attempt 401", "401", "http_4xx"},
		{"latest attempt 503", "503", "http_5xx"},
		{"connection error", "connection_refused", "connection_refused"},
		{"timeout", "timeout", "timeout"},
		{"tls error", "tls_error", "tls_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name+" reports the category and when failures began", func(t *testing.T) {
			h := newSubscribeTest(t, &stubVerifier{})
			got := refreshStatus(t, h, func(id string) {
				seedMCPAttempt(t, h, id, "a1", models.AttemptStatusSuccess, "200", at(0))
				seedMCPAttempt(t, h, id, "a2", models.AttemptStatusFailed, tt.code, at(10))
				seedMCPAttempt(t, h, id, "a3", models.AttemptStatusFailed, tt.code, at(20))
			})
			assert.Equal(t, true, got["active"])
			assert.Equal(t, tt.wantError, got["lastError"])
			assert.Equal(t, stamp(0), got["lastDeliveryAt"])
			assert.Equal(t, stamp(10), got["failedSince"], "the first failure after the last success")
		})
	}

	t.Run("a failing subscription that never succeeded reports failedSince from the whole history", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "401", at(0))
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusFailed, "401", at(3))
		})
		assert.Equal(t, "http_4xx", got["lastError"])
		assert.NotContains(t, got, "lastDeliveryAt")
		assert.Equal(t, stamp(0), got["failedSince"])
	})

	t.Run("a recovered subscription reports lastError null", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "401", at(0))
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusSuccess, "200", at(5))
		})
		assert.Contains(t, got, "lastError")
		assert.Nil(t, got["lastError"])
		assert.Equal(t, stamp(5), got["lastDeliveryAt"])
		assert.NotContains(t, got, "failedSince")
	})

	t.Run("no attempts reports lastError null", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(string) {})
		assert.Equal(t, map[string]any{"active": true, "lastError": nil}, got)
	})

	t.Run("a failure code with no category leaves lastError out, so it never reads as healthy", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "ERR", at(0))
		})
		assert.Equal(t, map[string]any{"active": true, "failedSince": stamp(0)}, got)
	})

	t.Run("a log store error does not fail the renewal and leaves lastError out", func(t *testing.T) {
		store := &failingLogStore{LogStore: logstore.NewMemLogStore()}
		h := newSubscribeTest(t, &stubVerifier{}, withLogStore(store))
		requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		store.fail = "ListAttempt"

		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, map[string]any{"active": true}, body.DeliveryStatus, "unknown health is not reported as healthy")
	})

	t.Run("the result never carries the response body or status text", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		seedMCPAttempt(t, h, first.ID, "a1", models.AttemptStatusFailed, "401", at(0))
		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, "http_4xx", body.DeliveryStatus["lastError"], "the failure was read, so the check below can fail")
		assert.NotContains(t, resp.Body.String(), "Invalid signature")
		assert.NotContains(t, resp.Body.String(), "401", "the status code is only a category")
		assert.ElementsMatch(t, []string{"active", "lastError", "failedSince"}, mapKeys(body.DeliveryStatus))
	})

	t.Run("it reads one bounded page of this subscription's attempts", func(t *testing.T) {
		store := &listRecordingLogStore{LogStore: logstore.NewMemLogStore()}
		h := newSubscribeTest(t, &stubVerifier{}, withLogStore(store))
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		assert.Empty(t, store.lists, "a first subscribe reads no attempts")

		requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		require.Len(t, store.lists, 1)
		req := store.lists[0]
		assert.Equal(t, []string{"t1"}, req.TenantIDs)
		assert.Equal(t, []string{first.ID}, req.DestinationIDs)
		assert.Equal(t, "desc", req.SortOrder)
		assert.Equal(t, 20, req.Limit)
		assert.Empty(t, req.Include, "no payload fields are read")
	})

	t.Run("a full page of failures with no success leaves failedSince out", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			for i := range 25 {
				seedMCPAttempt(t, h, id, fmt.Sprintf("a%02d", i), models.AttemptStatusFailed, "401", at(i))
			}
		})
		assert.Equal(t, "http_4xx", got["lastError"])
		assert.NotContains(t, got, "failedSince", "the run may reach back past the page")
	})

	t.Run("the query is bounded below by the subscription's creation", func(t *testing.T) {
		store := &listRecordingLogStore{LogStore: logstore.NewMemLogStore()}
		h := newSubscribeTest(t, &stubVerifier{}, withLogStore(store))
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		created := storedSubscription(t, h, first.ID).CreatedAt

		requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		require.Len(t, store.lists, 1)
		require.NotNil(t, store.lists[0].TimeFilter.GTE)
		assert.True(t, store.lists[0].TimeFilter.GTE.Equal(created), "a young subscription reads back to its creation")
		assert.Nil(t, store.lists[0].TimeFilter.LTE)
	})

	t.Run("a long-lived subscription reads back at most 30 days", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		old := storedSubscription(t, h, first.ID)
		old.CreatedAt = time.Now().Add(-90 * 24 * time.Hour)
		require.NoError(t, h.tenantStore.UpsertDestination(t.Context(), *old))
		seedMCPAttempt(t, h, first.ID, "a1", models.AttemptStatusFailed, "401", time.Now().Add(-45*24*time.Hour))

		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Nil(t, body.DeliveryStatus["lastError"], "a failure older than the window is not read")

		seedMCPAttempt(t, h, first.ID, "a2", models.AttemptStatusFailed, "401", time.Now().Add(-10*24*time.Hour))
		resp = postMCP(h, mcpSubscribePath, subscribeParams())
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, "http_4xx", body.DeliveryStatus["lastError"], "a failure inside the window is read")
	})

	t.Run("a failure run clipped by the 30-day window leaves failedSince out", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		old := storedSubscription(t, h, first.ID)
		old.CreatedAt = time.Now().Add(-90 * 24 * time.Hour)
		require.NoError(t, h.tenantStore.UpsertDestination(t.Context(), *old))
		seedMCPAttempt(t, h, first.ID, "a1", models.AttemptStatusFailed, "401", time.Now().Add(-45*24*time.Hour))
		seedMCPAttempt(t, h, first.ID, "a2", models.AttemptStatusFailed, "401", time.Now().Add(-10*24*time.Hour))

		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, "http_4xx", body.DeliveryStatus["lastError"])
		assert.NotContains(t, body.DeliveryStatus, "failedSince", "the run may reach back past the window")
	})

	t.Run("a success inside the window still dates a run on an old subscription", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		old := storedSubscription(t, h, first.ID)
		old.CreatedAt = time.Now().Add(-90 * 24 * time.Hour)
		require.NoError(t, h.tenantStore.UpsertDestination(t.Context(), *old))
		success := time.Now().Add(-20 * 24 * time.Hour).Truncate(time.Second)
		failure := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
		seedMCPAttempt(t, h, first.ID, "a1", models.AttemptStatusSuccess, "200", success)
		seedMCPAttempt(t, h, first.ID, "a2", models.AttemptStatusFailed, "401", failure)

		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, failure.UTC().Format(time.RFC3339), body.DeliveryStatus["failedSince"])
		assert.Equal(t, success.UTC().Format(time.RFC3339), body.DeliveryStatus["lastDeliveryAt"])
	})

	t.Run("a failure from before the subscription was created is ignored", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			// An earlier incarnation with the same derived id.
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "401", time.Now().Add(-time.Hour))
		})
		assert.Equal(t, map[string]any{"active": true, "lastError": nil}, got)
	})

	t.Run("a log store that does not answer in time falls back to active only", func(t *testing.T) {
		store := &blockingLogStore{LogStore: logstore.NewMemLogStore()}
		h := newSubscribeTest(t, &stubVerifier{}, withLogStore(store))
		requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))

		start := time.Now()
		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		elapsed := time.Since(start)
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, map[string]any{"active": true}, body.DeliveryStatus)
		assert.GreaterOrEqual(t, elapsed, time.Second, "it waited for the timeout")
		assert.Less(t, elapsed, 5*time.Second)
	})

	t.Run("attempt times are reported in whole seconds", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusSuccess, "200", at(0).Add(250*time.Millisecond))
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusFailed, "401", at(1).Add(999*time.Millisecond))
		})
		assert.Equal(t, stamp(0), got["lastDeliveryAt"])
		assert.Equal(t, stamp(1), got["failedSince"])
	})

	t.Run("a disabled subscription reports active false with its history", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		first := requireSubscribed(t, postMCP(h, mcpSubscribePath, subscribeParams()))
		disabled := storedSubscription(t, h, first.ID)
		now := time.Now()
		disabled.DisabledAt = &now
		require.NoError(t, h.tenantStore.UpsertDestination(t.Context(), *disabled))
		seedMCPAttempt(t, h, first.ID, "a1", models.AttemptStatusSuccess, "200", at(0))
		seedMCPAttempt(t, h, first.ID, "a2", models.AttemptStatusFailed, "401", at(1))

		resp := postMCP(h, mcpSubscribePath, subscribeParams())
		requireSubscribed(t, resp)
		var body struct {
			DeliveryStatus map[string]any `json:"deliveryStatus"`
		}
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
		assert.Equal(t, map[string]any{
			"active": false, "lastError": "http_4xx", "lastDeliveryAt": stamp(0), "failedSince": stamp(1),
		}, body.DeliveryStatus)
		assert.Nil(t, storedSubscription(t, h, first.ID).DisabledAt, "the renewal re-enables it")
	})

	t.Run("an uncategorised latest failure leaves lastError out and still dates the failure run", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "401", at(0))
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusFailed, "401", at(1))
			seedMCPAttempt(t, h, id, "a3", models.AttemptStatusFailed, "ERR", at(2))
		})
		assert.NotContains(t, got, "lastError", "ERR fits no category, and null would read as healthy")
		assert.Equal(t, stamp(0), got["failedSince"], "failedSince counts every failed attempt, categorised or not")
		assert.NotContains(t, got, "lastDeliveryAt")
	})

	t.Run("another tenant's attempts under the same destination id are not counted", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			e := ef.AnyPointer(ef.WithID("e-other"), ef.WithTenantID("t2"), ef.WithTopic("user.created"))
			a := attemptForEvent(e, af.WithID("a-other"), af.WithDestinationID(id),
				af.WithStatus(models.AttemptStatusFailed), af.WithCode("503"), af.WithTime(at(0)))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{{Event: e, Attempt: a}}))
		})
		assert.Equal(t, map[string]any{"active": true, "lastError": nil}, got)
	})

	t.Run("lastError follows attempt time, so a failing retry of an older event wins over a newer success", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusSuccess, "200", at(0)) // event e-a1
			seedMCPAttempt(t, h, id, "a2", models.AttemptStatusFailed, "503", at(5))  // retry of another event
		})
		assert.Equal(t, "http_5xx", got["lastError"])
	})
}
