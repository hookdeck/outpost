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
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	stamp := func(minutes int) string { return at(minutes).Format(time.RFC3339) }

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

	t.Run("a failure code with no category reports lastError null", func(t *testing.T) {
		h := newSubscribeTest(t, &stubVerifier{})
		got := refreshStatus(t, h, func(id string) {
			seedMCPAttempt(t, h, id, "a1", models.AttemptStatusFailed, "ERR", at(0))
		})
		assert.Contains(t, got, "lastError")
		assert.Nil(t, got["lastError"])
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
		raw := postMCP(h, mcpSubscribePath, subscribeParams()).Body.String()
		assert.NotContains(t, raw, "Invalid signature")
		assert.NotContains(t, raw, "Unauthorized")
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
}
