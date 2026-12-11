package apirouter_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/apirouter"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/util/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// attemptForEvent creates an attempt that references the given event.
func attemptForEvent(event *models.Event, opts ...func(*models.Attempt)) *models.Attempt {
	return af.AnyPointer(append([]func(*models.Attempt){
		af.WithEventID(event.ID),
		af.WithTenantID(event.TenantID),
		af.WithDestinationID(event.DestinationID),
	}, opts...)...)
}

type destinationAuth func(*http.Request) *http.Request

// forEachDestinationAuth runs fn with the API key and with tenant t1's JWT,
// each against a fresh store holding:
//   - tenant t1: destination d1 with event e1 and attempt a1, and event
//     e-expired and attempt a-expired of the destination "expired", deleted
//     so long ago that the tenant store has no record of it
//   - tenant t2: destination d2 with attempt a2
func forEachDestinationAuth(t *testing.T, name string, fn func(t *testing.T, h *apiTest, auth destinationAuth)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		for _, authName := range []string{"api key", "jwt"} {
			t.Run(authName, func(t *testing.T) {
				h := newAPITest(t)
				require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
				require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t2"))))
				require.NoError(t, h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1"))))
				require.NoError(t, h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d2"), df.WithTenantID("t2"))))

				e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"), ef.WithMatchedDestinationIDs([]string{"d1"}))
				e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t2"), ef.WithDestinationID("d2"), ef.WithMatchedDestinationIDs([]string{"d2"}))
				expired := ef.AnyPointer(ef.WithID("e-expired"), ef.WithTenantID("t1"), ef.WithDestinationID("expired"), ef.WithMatchedDestinationIDs([]string{"expired"}))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e1, Attempt: attemptForEvent(e1, af.WithID("a1"))},
					{Event: e2, Attempt: attemptForEvent(e2, af.WithID("a2"))},
					{Event: expired, Attempt: attemptForEvent(expired, af.WithID("a-expired"))},
				}))

				auth := h.withAPIKey
				if authName == "jwt" {
					auth = func(req *http.Request) *http.Request { return h.withJWT(req, "t1") }
				}
				fn(t, h, auth)
			})
		}
	})
}

func TestAPI_Events(t *testing.T) {
	t.Run("List", func(t *testing.T) {
		t.Run("api key returns all events", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 2)
		})

		t.Run("api key with tenant_id filter", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?tenant_id[0]=t1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 1)
			assert.Equal(t, e1.ID, result.Models[0].ID)
		})

		t.Run("api key with multiple tenant_id filter", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			e3 := ef.AnyPointer(ef.WithTenantID("t3"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
				{Event: e3, Attempt: attemptForEvent(e3)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?tenant_id[0]=t1&tenant_id[1]=t2", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 2)
		})

		t.Run("id filter returns matching events", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"))
			e3 := ef.AnyPointer(ef.WithID("e3"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
				{Event: e3, Attempt: attemptForEvent(e3)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?id[0]=e1&id[1]=e3", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			require.Len(t, result.Models, 2)
			ids := []string{result.Models[0].ID, result.Models[1].ID}
			assert.Contains(t, ids, "e1")
			assert.Contains(t, ids, "e3")
		})

		t.Run("api key with topic filter", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithTopic("user.created"))
			e2 := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithTopic("user.updated"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?topic[0]=user.created", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 1)
			assert.Equal(t, "user.created", result.Models[0].Topic)
		})

		t.Run("default pagination metadata", func(t *testing.T) {
			h := newAPITest(t)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Equal(t, "time", result.Pagination.OrderBy)
			assert.Equal(t, "desc", result.Pagination.Dir)
			assert.Equal(t, 100, result.Pagination.Limit)
			assert.Nil(t, result.Pagination.Next)
			assert.Nil(t, result.Pagination.Prev)
		})

		t.Run("jwt returns own tenant events", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 1)
			assert.Equal(t, e1.ID, result.Models[0].ID)
		})

		t.Run("jwt with matching tenant_id returns 200", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?tenant_id[0]=t1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.EventPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			require.Len(t, result.Models, 1)
			assert.Equal(t, e1.ID, result.Models[0].ID)
		})

		t.Run("jwt with mismatched tenant_id returns 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?tenant_id[0]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusForbidden, resp.Code)
		})

		t.Run("jwt with multiple tenant_ids returns 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events?tenant_id[0]=t1&tenant_id[1]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusForbidden, resp.Code)
		})

		// Pagination, filtering, and validation are tested comprehensively under
		// TestAPI_Attempts since attempts are the primary query surface. Events
		// share the same underlying pagination/filter machinery (ParseCursors,
		// ParseDir, ParseOrderBy, ParseDateFilter) so we keep a lighter smoke
		// suite here to confirm the wiring without duplicating every scenario.

		t.Run("Pagination", func(t *testing.T) {
			h := newAPITest(t)

			now := time.Now()
			e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithTime(now.Add(-2*time.Second)))
			e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"), ef.WithTime(now.Add(-1*time.Second)))
			e3 := ef.AnyPointer(ef.WithID("e3"), ef.WithTenantID("t1"), ef.WithTime(now))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
				{Event: e3, Attempt: attemptForEvent(e3)},
			}))

			t.Run("forward pagination returns pages in order", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e3", result.Models[0].ID)
				assert.NotNil(t, result.Pagination.Next)
				assert.Nil(t, result.Pagination.Prev)
			})

			t.Run("next cursor returns second page", func(t *testing.T) {
				// Get first page
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))
				require.NotNil(t, page1.Pagination.Next)

				// Get second page
				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var page2 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))
				require.Len(t, page2.Models, 1)
				assert.Equal(t, "e2", page2.Models[0].ID)
				assert.NotNil(t, page2.Pagination.Next)
				assert.NotNil(t, page2.Pagination.Prev)
			})

			t.Run("last page has no next cursor", func(t *testing.T) {
				// Get first page
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))

				// Get second page
				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page2 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))

				// Get third (last) page
				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&next=%s", *page2.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var page3 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page3))
				require.Len(t, page3.Models, 1)
				assert.Equal(t, "e1", page3.Models[0].ID)
				assert.Nil(t, page3.Pagination.Next)
				assert.NotNil(t, page3.Pagination.Prev)
			})

			t.Run("prev cursor returns previous page", func(t *testing.T) {
				// Navigate to last page
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page2 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&next=%s", *page2.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page3 apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page3))
				require.NotNil(t, page3.Pagination.Prev)

				// Go back
				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/events?limit=1&prev=%s", *page3.Pagination.Prev), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var prevPage apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &prevPage))
				require.Len(t, prevPage.Models, 1)
				assert.Equal(t, "e2", prevPage.Models[0].ID)
			})

			t.Run("dir asc reverses order", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=1&dir=asc", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e1", result.Models[0].ID)
			})

			t.Run("limit caps results", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?limit=2", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 2)
				assert.NotNil(t, result.Pagination.Next)
			})
		})

		t.Run("Filtering", func(t *testing.T) {
			h := newAPITest(t)

			now := time.Now()
			e1 := ef.AnyPointer(
				ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"),
				ef.WithMatchedDestinationIDs([]string{"d1"}),
				ef.WithTopic("user.created"), ef.WithTime(now.Add(-2*time.Hour)),
			)
			e2 := ef.AnyPointer(
				ef.WithID("e2"), ef.WithTenantID("t1"), ef.WithDestinationID("d2"),
				ef.WithMatchedDestinationIDs([]string{"d2"}),
				ef.WithTopic("user.updated"), ef.WithTime(now),
			)
			e3 := ef.AnyPointer(
				ef.WithID("e3"), ef.WithTenantID("t2"), ef.WithDestinationID("d3"),
				ef.WithMatchedDestinationIDs([]string{"d3"}),
				ef.WithTopic("user.created"), ef.WithTime(now),
			)
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
				{Event: e3, Attempt: attemptForEvent(e3)},
			}))

			t.Run("destination_id filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?destination_id=d1", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e1", result.Models[0].ID)
			})

			t.Run("multiple topics filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?topic[0]=user.created&topic[1]=user.updated", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 3)
			})

			t.Run("single topic filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?topic[0]=user.updated", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e2", result.Models[0].ID)
			})

			t.Run("single topic filter plain format", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?topic=user.updated", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e2", result.Models[0].ID)
			})

			t.Run("time gte filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[gte]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 2)
			})

			t.Run("time lte filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[lte]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e1", result.Models[0].ID)
			})

			t.Run("time gt filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[gt]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 2)
				for _, e := range result.Models {
					assert.NotEqual(t, "e1", e.ID)
				}
			})

			t.Run("time lt filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[lt]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e1", result.Models[0].ID)
			})

			t.Run("combined filters", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?topic[0]=user.created&tenant_id[0]=t1", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "e1", result.Models[0].ID)
			})
		})

		t.Run("Validation", func(t *testing.T) {
			t.Run("invalid dir returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?dir=sideways", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})

			t.Run("invalid order_by returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?order_by=name", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})

			t.Run("both next and prev returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?next=abc&prev=def", nil)
				resp := h.do(h.withAPIKey(req))

				testutil.RequireValidationError(t, resp, "query.cursor", "cannot specify both 'next' and 'prev' cursors")
			})

			t.Run("invalid date format returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?time[gte]=not-a-date", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})
		})
	})

	t.Run("Retrieve", func(t *testing.T) {
		t.Run("api key returns event", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var event apirouter.APIEvent
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &event))
			assert.Equal(t, "e1", event.ID)
		})

		t.Run("nonexistent event returns 404", func(t *testing.T) {
			h := newAPITest(t)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/nope", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("jwt returns own event", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var event apirouter.APIEvent
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &event))
			assert.Equal(t, "e1", event.ID)
		})

		t.Run("jwt other tenant event returns 404", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("jwt with tenant_id query param on retrieve is ignored", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			// tenant_id query param is ignored on retrieve — ACL uses JWT tenant only
			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1?tenant_id[0]=t1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var event apirouter.APIEvent
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &event))
			assert.Equal(t, "e1", event.ID)
		})

		t.Run("jwt retrieve other tenant event returns 404 not 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			// Even with tenant_id param pointing to the event's actual tenant,
			// ACL is enforced via JWT tenant — returns 404 not 403
			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1?tenant_id[0]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("api key with tenant_id query param filters event", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1?tenant_id=t1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var event apirouter.APIEvent
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &event))
			assert.Equal(t, "e1", event.ID)
		})

		t.Run("api key with wrong tenant_id query param returns 404", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: attemptForEvent(e)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/events/e1?tenant_id=t2", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})
	})

	t.Run("no auth returns 401", func(t *testing.T) {
		h := newAPITest(t)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
		resp := h.do(req)

		require.Equal(t, http.StatusUnauthorized, resp.Code)
	})
}

func TestAPI_Attempts(t *testing.T) {
	t.Run("List", func(t *testing.T) {
		t.Run("api key returns all attempts", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.AttemptPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 2)
		})

		t.Run("api key with tenant_id filter", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?tenant_id[0]=t1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.AttemptPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 1)
		})

		t.Run("jwt returns own tenant attempts", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithTenantID("t2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
				{Event: e2, Attempt: attemptForEvent(e2)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.AttemptPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			assert.Len(t, result.Models, 1)
		})

		t.Run("jwt with matching tenant_id returns 200", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e1 := ef.AnyPointer(ef.WithTenantID("t1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1)},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?tenant_id[0]=t1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.AttemptPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			require.Len(t, result.Models, 1)
			assert.Equal(t, e1.TenantID, result.Models[0].TenantID)
		})

		t.Run("jwt with mismatched tenant_id returns 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?tenant_id[0]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusForbidden, resp.Code)
		})

		t.Run("jwt with multiple tenant_ids returns 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?tenant_id[0]=t1&tenant_id[1]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusForbidden, resp.Code)
		})

		t.Run("Pagination", func(t *testing.T) {
			h := newAPITest(t)

			now := time.Now()
			e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithTime(now.Add(-2*time.Second)))
			e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"), ef.WithTime(now.Add(-1*time.Second)))
			e3 := ef.AnyPointer(ef.WithID("e3"), ef.WithTenantID("t1"), ef.WithTime(now))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: attemptForEvent(e1, af.WithID("a1"), af.WithTime(now.Add(-2*time.Second)))},
				{Event: e2, Attempt: attemptForEvent(e2, af.WithID("a2"), af.WithTime(now.Add(-1*time.Second)))},
				{Event: e3, Attempt: attemptForEvent(e3, af.WithID("a3"), af.WithTime(now))},
			}))

			t.Run("forward pagination returns pages in order", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a3", result.Models[0].ID)
				assert.NotNil(t, result.Pagination.Next)
				assert.Nil(t, result.Pagination.Prev)
			})

			t.Run("next cursor returns second page", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))
				require.NotNil(t, page1.Pagination.Next)

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var page2 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))
				require.Len(t, page2.Models, 1)
				assert.Equal(t, "a2", page2.Models[0].ID)
				assert.NotNil(t, page2.Pagination.Next)
				assert.NotNil(t, page2.Pagination.Prev)
			})

			t.Run("last page has no next cursor", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page2 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&next=%s", *page2.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var page3 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page3))
				require.Len(t, page3.Models, 1)
				assert.Equal(t, "a1", page3.Models[0].ID)
				assert.Nil(t, page3.Pagination.Next)
				assert.NotNil(t, page3.Pagination.Prev)
			})

			t.Run("prev cursor returns previous page", func(t *testing.T) {
				// Navigate to last page
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=1&dir=desc", nil)
				resp := h.do(h.withAPIKey(req))
				var page1 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page1))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&next=%s", *page1.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page2 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page2))

				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&next=%s", *page2.Pagination.Next), nil)
				resp = h.do(h.withAPIKey(req))
				var page3 apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &page3))
				require.NotNil(t, page3.Pagination.Prev)

				// Go back
				req = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/attempts?limit=1&prev=%s", *page3.Pagination.Prev), nil)
				resp = h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var prevPage apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &prevPage))
				require.Len(t, prevPage.Models, 1)
				assert.Equal(t, "a2", prevPage.Models[0].ID)
			})

			t.Run("dir asc reverses order", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=1&dir=asc", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("limit caps results", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?limit=2", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 2)
				assert.NotNil(t, result.Pagination.Next)
			})
		})

		t.Run("Filtering", func(t *testing.T) {
			h := newAPITest(t)

			now := time.Now()
			e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"), ef.WithTopic("user.created"))
			e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"), ef.WithDestinationID("d2"), ef.WithTopic("user.updated"))
			a1 := attemptForEvent(e1, af.WithID("a1"), af.WithStatus("success"), af.WithTime(now.Add(-2*time.Hour)))
			a2 := attemptForEvent(e2, af.WithID("a2"), af.WithStatus("failed"), af.WithTime(now))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: a1},
				{Event: e2, Attempt: a2},
			}))

			t.Run("status filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?status=success", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("event_id filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?event_id=e1", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("destination_id filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?destination_id=d1", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("time gte filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[gte]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a2", result.Models[0].ID)
			})

			t.Run("time lte filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[lte]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("time gt filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[gt]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a2", result.Models[0].ID)
			})

			t.Run("time lt filter", func(t *testing.T) {
				cutoff := now.Add(-1 * time.Hour).UTC().Format(time.RFC3339)
				v := url.Values{}
				v.Set("time[lt]", cutoff)
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?"+v.Encode(), nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})

			t.Run("topic filter", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?topic=user.created", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
			})
		})

		t.Run("destination_type filter and response", func(t *testing.T) {
			h := newAPITest(t)

			e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"))
			a1 := attemptForEvent(e1, af.WithID("a1"), af.WithDestinationType("webhook"))
			a2 := attemptForEvent(e2, af.WithID("a2"), af.WithDestinationType("sqs"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e1, Attempt: a1},
				{Event: e2, Attempt: a2},
			}))

			t.Run("filter by destination_type", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?destination_type[0]=webhook", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, "a1", result.Models[0].ID)
				assert.Equal(t, "webhook", result.Models[0].DestinationType)
			})

			t.Run("destination_type present in response", func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 2)
				types := map[string]bool{}
				for _, m := range result.Models {
					types[m.DestinationType] = true
				}
				assert.True(t, types["webhook"])
				assert.True(t, types["sqs"])
			})
		})

		t.Run("Validation", func(t *testing.T) {
			t.Run("invalid dir returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?dir=sideways", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})

			t.Run("invalid order_by returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?order_by=name", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})

			t.Run("both next and prev returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?next=abc&prev=def", nil)
				resp := h.do(h.withAPIKey(req))

				testutil.RequireValidationError(t, resp, "query.cursor", "cannot specify both 'next' and 'prev' cursors")
			})

			t.Run("invalid date format returns 422", func(t *testing.T) {
				h := newAPITest(t)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?time[gte]=not-a-date", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
			})
		})
	})

	t.Run("Retrieve", func(t *testing.T) {
		t.Run("api key returns attempt", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"), af.WithLatencyMs(212))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var attempt apirouter.APIAttempt
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
			assert.Equal(t, "a1", attempt.ID)
			require.NotNil(t, attempt.LatencyMs)
			assert.Equal(t, int64(212), *attempt.LatencyMs)
		})

		t.Run("attempt without latency serializes null", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a2"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a2", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))
			require.Contains(t, raw, "latency_ms", "latency_ms is always present")
			assert.Equal(t, "null", string(raw["latency_ms"]))
		})

		t.Run("nonexistent attempt returns 404", func(t *testing.T) {
			h := newAPITest(t)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/nope", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("jwt returns own attempt", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var attempt apirouter.APIAttempt
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
			assert.Equal(t, "a1", attempt.ID)
		})

		t.Run("jwt other tenant attempt returns 404", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithTenantID("t2"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("jwt with tenant_id query param on retrieve is ignored", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?tenant_id[0]=t1", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusOK, resp.Code)

			var attempt apirouter.APIAttempt
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
			assert.Equal(t, "a1", attempt.ID)
		})

		t.Run("jwt retrieve other tenant attempt returns 404 not 403", func(t *testing.T) {
			h := newAPITest(t)
			h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))

			e := ef.AnyPointer(ef.WithTenantID("t2"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?tenant_id[0]=t2", nil)
			resp := h.do(h.withJWT(req, "t1"))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("api key with tenant_id query param filters attempt", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?tenant_id=t1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var attempt apirouter.APIAttempt
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
			assert.Equal(t, "a1", attempt.ID)
		})

		t.Run("api key with wrong tenant_id query param returns 404", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?tenant_id=t2", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusNotFound, resp.Code)
		})

		t.Run("include event expands event summary", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithTopic("user.created"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=event", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			// With include=event, the event field is an object (not just an ID)
			eventMap, ok := raw["event"].(map[string]any)
			require.True(t, ok, "event should be an object when include=event")
			assert.Equal(t, "e1", eventMap["id"])
			assert.Equal(t, "user.created", eventMap["topic"])
			// Summary does not include data
			_, hasData := eventMap["data"]
			assert.False(t, hasData)
		})

		t.Run("include event.data expands event with data", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(
				ef.WithID("e1"), ef.WithTenantID("t1"),
				ef.WithDataMap(map[string]any{"key": "val"}),
			)
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=event.data", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			eventMap, ok := raw["event"].(map[string]any)
			require.True(t, ok, "event should be an object when include=event.data")
			assert.Equal(t, "e1", eventMap["id"])
			dataMap, ok := eventMap["data"].(map[string]any)
			require.True(t, ok, "event.data should be present")
			assert.Equal(t, "val", dataMap["key"])
		})

		t.Run("include response data", func(t *testing.T) {
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"))
			a := attemptForEvent(e, af.WithID("a1"), func(att *models.Attempt) {
				att.ResponseData = map[string]interface{}{
					"status": "ok",
					"body":   "response-body",
				}
			})
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=response_data", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			respData, ok := raw["response_data"].(map[string]any)
			require.True(t, ok, "response_data should be an object when include=response_data")
			assert.Equal(t, "ok", respData["status"])
			assert.Equal(t, "response-body", respData["body"])
		})

		t.Run("include destination expands destination on retrieve", func(t *testing.T) {
			h := newAPITest(t)

			require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
			dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"), df.WithCredentials(map[string]string{"secret": "whsec_test"}))
			require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			destMap, ok := raw["destination"].(map[string]any)
			require.True(t, ok, "destination should be an object when include=destination")
			assert.Equal(t, "d1", destMap["id"])
			assert.Equal(t, "t1", destMap["tenant_id"])
			assert.Contains(t, destMap, "target")
			assert.NotContains(t, destMap, "credentials")
		})

		t.Run("include destination on list populates destination", func(t *testing.T) {
			h := newAPITest(t)

			require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
			dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"), df.WithCredentials(map[string]string{"secret": "whsec_test"}))
			require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var result apirouter.AttemptPaginatedResult
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
			require.Len(t, result.Models, 1)

			// Re-parse as raw to check the destination field
			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))
			models := raw["models"].([]any)
			attempt := models[0].(map[string]any)
			destMap, ok := attempt["destination"].(map[string]any)
			require.True(t, ok, "destination should be an object when include=destination")
			assert.Equal(t, "d1", destMap["id"])
			assert.NotContains(t, destMap, "credentials")
		})

		t.Run("without include destination field is omitted", func(t *testing.T) {
			h := newAPITest(t)

			require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
			dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"))
			require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			_, hasDestination := raw["destination"]
			assert.False(t, hasDestination, "destination should be omitted without include=destination")
		})

		t.Run("include destination with soft-deleted destination omits field", func(t *testing.T) {
			h := newAPITest(t)

			require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
			dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"))
			require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			// Soft-delete the destination after the attempt was recorded
			require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", "d1"))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			_, hasDestination := raw["destination"]
			assert.False(t, hasDestination, "destination should be omitted when destination is deleted")
		})

		t.Run("include destination with nonexistent destination omits field", func(t *testing.T) {
			// Simulates TTL-expired destination: attempt references a destination
			// that no longer exists in the tenant store at all.
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("gone"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/a1?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))

			_, hasDestination := raw["destination"]
			assert.False(t, hasDestination, "destination should be omitted when destination doesn't exist")
		})

		t.Run("include destination on list with soft-deleted destination omits field", func(t *testing.T) {
			h := newAPITest(t)

			require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
			dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"))
			require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			// Soft-delete the destination after the attempt was recorded
			require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", "d1"))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))
			models := raw["models"].([]any)
			attempt := models[0].(map[string]any)
			_, hasDestination := attempt["destination"]
			assert.False(t, hasDestination, "destination should be omitted when destination is deleted")
		})

		t.Run("include destination on list with nonexistent destination omits field", func(t *testing.T) {
			// Simulates TTL-expired destination on list endpoint.
			h := newAPITest(t)

			e := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("gone"))
			a := attemptForEvent(e, af.WithID("a1"))
			require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
				{Event: e, Attempt: a},
			}))

			req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?include=destination", nil)
			resp := h.do(h.withAPIKey(req))

			require.Equal(t, http.StatusOK, resp.Code)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))
			models := raw["models"].([]any)
			attempt := models[0].(map[string]any)
			_, hasDestination := attempt["destination"]
			assert.False(t, hasDestination, "destination should be omitted when destination doesn't exist")
		})
	})

	t.Run("DestinationAttempts", func(t *testing.T) {
		t.Run("List", func(t *testing.T) {
			t.Run("api key returns attempts for destination", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				e1 := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				e2 := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d2"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e1, Attempt: attemptForEvent(e1)},
					{Event: e2, Attempt: attemptForEvent(e2)},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 1)
				assert.Equal(t, "d1", result.Models[0].DestinationID)
			})

			t.Run("excludes attempts from other tenants same destination", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				e1 := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				e2 := ef.AnyPointer(ef.WithTenantID("t2"), ef.WithDestinationID("d1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e1, Attempt: attemptForEvent(e1)},
					{Event: e2, Attempt: attemptForEvent(e2)},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 1)
			})

			t.Run("jwt returns attempts for own destination", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				e := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: attemptForEvent(e)},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts", nil)
				resp := h.do(h.withJWT(req, "t1"))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Len(t, result.Models, 1)
			})

			t.Run("jwt with event_id filter returns only that event's attempts", func(t *testing.T) {
				// The portal's "Filter by event ID" sends this request.
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				now := time.Now()
				e1 := ef.AnyPointer(ef.WithID("e1"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				e2 := ef.AnyPointer(ef.WithID("e2"), ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e1, Attempt: attemptForEvent(e1, af.WithID("a1"), af.WithStatus("failed"), af.WithTime(now.Add(-time.Minute)))},
					{Event: e1, Attempt: attemptForEvent(e1, af.WithID("a2"), af.WithStatus("success"), af.WithTime(now))},
					{Event: e2, Attempt: attemptForEvent(e2, af.WithID("a3"), af.WithTime(now))},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts?event_id=e1", nil)
				resp := h.do(h.withJWT(req, "t1"))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 2)
				for _, a := range result.Models {
					assert.Equal(t, "e1", a.EventID)
				}
			})

			t.Run("jwt other tenant returns 403", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t2")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t2")))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t2/destinations/d1/attempts", nil)
				resp := h.do(h.withJWT(req, "t1"))

				require.Equal(t, http.StatusForbidden, resp.Code)
			})

			t.Run("destination without attempts returns empty list", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.AttemptPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				assert.Empty(t, result.Models)
			})

			forEachDestinationAuth(t, "destination that never existed returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/missing/attempts", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "destination of another tenant returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				// t2 owns d2 and its attempt.
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d2/attempts", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "deleted destination returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", "d1"))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "deleted destination whose record has expired returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				// Its attempt is still in the log store.
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/expired/attempts", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "unknown destination with an invalid query returns 404 rather than 422 or 400", func(t *testing.T, h *apiTest, auth destinationAuth) {
				// The destination is checked before the query is validated.
				for _, query := range []string{"dir=sideways", "order_by=id", "time[gte]=yesterday", "limit=0", "next=not-a-cursor", "next=a&prev=b"} {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/missing/attempts?"+query, nil)
					resp := h.do(auth(req))

					testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
				}
			})

			t.Run("include destination on destination-scoped list", func(t *testing.T) {
				h := newAPITest(t)
				require.NoError(t, h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1"))))
				dest := df.Any(df.WithID("d1"), df.WithTenantID("t1"))
				require.NoError(t, h.tenantStore.CreateDestination(t.Context(), dest))

				e := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				a := attemptForEvent(e, af.WithID("a1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: a},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts?include=destination", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var raw map[string]any
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &raw))
				models := raw["models"].([]any)
				attempt := models[0].(map[string]any)
				destMap, ok := attempt["destination"].(map[string]any)
				require.True(t, ok, "destination should be an object when include=destination")
				assert.Equal(t, "d1", destMap["id"])
			})
		})

		t.Run("Retrieve", func(t *testing.T) {
			t.Run("api key retrieves specific attempt", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))

				e := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d1"))
				a := attemptForEvent(e, af.WithID("a1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: a},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/a1", nil)
				resp := h.do(h.withAPIKey(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var attempt apirouter.APIAttempt
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
				assert.Equal(t, "a1", attempt.ID)
				assert.Equal(t, "d1", attempt.DestinationID)
			})

			t.Run("attempt belonging to different destination returns 404", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d2"), df.WithTenantID("t1")))

				e := ef.AnyPointer(ef.WithTenantID("t1"), ef.WithDestinationID("d2"))
				a := attemptForEvent(e, af.WithID("a1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: a},
				}))

				// Request via d1's path, but attempt belongs to d2
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/a1", nil)
				resp := h.do(h.withAPIKey(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "attempt not found")
			})

			t.Run("attempt belonging to other tenant destination returns 404", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t2")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t1")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d2"), df.WithTenantID("t2")))

				e := ef.AnyPointer(ef.WithTenantID("t2"), ef.WithDestinationID("d2"))
				a := attemptForEvent(e, af.WithID("a1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: a},
				}))

				// d1 belongs to t1 (valid), but a1 belongs to d2/t2
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/a1", nil)
				resp := h.do(h.withAPIKey(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "attempt not found")
			})

			t.Run("jwt other tenant returns 403", func(t *testing.T) {
				h := newAPITest(t)
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t1")))
				h.tenantStore.UpsertTenant(t.Context(), tf.Any(tf.WithID("t2")))
				h.tenantStore.CreateDestination(t.Context(), df.Any(df.WithID("d1"), df.WithTenantID("t2")))

				e := ef.AnyPointer(ef.WithTenantID("t2"), ef.WithDestinationID("d1"))
				a := attemptForEvent(e, af.WithID("a1"))
				require.NoError(t, h.logStore.InsertMany(t.Context(), []*models.LogEntry{
					{Event: e, Attempt: a},
				}))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t2/destinations/d1/attempts/a1", nil)
				resp := h.do(h.withJWT(req, "t1"))

				require.Equal(t, http.StatusForbidden, resp.Code)
			})

			forEachDestinationAuth(t, "destination that never existed returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/missing/attempts/a1", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "destination of another tenant returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				// t2 owns d2 and its attempt a2.
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d2/attempts/a2", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "unknown destination and unknown attempt returns destination not found rather than attempt not found", func(t *testing.T, h *apiTest, auth destinationAuth) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/missing/attempts/missing", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "missing attempt returns 404", func(t *testing.T, h *apiTest, auth destinationAuth) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/missing", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "attempt not found")
			})

			forEachDestinationAuth(t, "deleted destination returns 404 for its attempt", func(t *testing.T, h *apiTest, auth destinationAuth) {
				require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", "d1"))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/a1", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "deleted destination and unknown attempt returns destination not found", func(t *testing.T, h *apiTest, auth destinationAuth) {
				require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", "d1"))

				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/d1/attempts/missing", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})

			forEachDestinationAuth(t, "deleted destination whose record has expired returns 404 for its attempt", func(t *testing.T, h *apiTest, auth destinationAuth) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/tenants/t1/destinations/expired/attempts/a-expired", nil)
				resp := h.do(auth(req))

				testutil.RequireErrorResponse(t, resp, http.StatusNotFound, "destination not found")
			})
		})
	})

	// Deleting a destination closes its own routes; its events and attempts
	// stay in the log store and readable through the top-level routes.
	t.Run("DeletedDestinationHistory", func(t *testing.T) {
		destinations := []struct {
			name          string
			destinationID string
			eventID       string
			attemptID     string
			deleteRecord  bool
		}{
			{"deleted destination", "d1", "e1", "a1", true},
			{"deleted destination whose record has expired", "expired", "e-expired", "a-expired", false},
		}
		for _, d := range destinations {
			setup := func(t *testing.T, h *apiTest) {
				if d.deleteRecord {
					require.NoError(t, h.tenantStore.DeleteDestination(t.Context(), "t1", d.destinationID))
				}
			}

			forEachDestinationAuth(t, d.name+" keeps its attempts on the attempts list", func(t *testing.T, h *apiTest, auth destinationAuth) {
				setup(t, h)

				for _, query := range []string{"", "&include=destination"} {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts?destination_id="+d.destinationID+query, nil)
					resp := h.do(auth(req))

					require.Equal(t, http.StatusOK, resp.Code)

					var result struct {
						Models []map[string]any `json:"models"`
					}
					require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
					require.Len(t, result.Models, 1)
					assert.Equal(t, d.attemptID, result.Models[0]["id"])
					assert.Equal(t, d.destinationID, result.Models[0]["destination_id"])
					assert.NotContains(t, result.Models[0], "destination")
				}
			})

			forEachDestinationAuth(t, d.name+" keeps its attempt on the attempt route", func(t *testing.T, h *apiTest, auth destinationAuth) {
				setup(t, h)

				for _, query := range []string{"", "?include=destination"} {
					req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts/"+d.attemptID+query, nil)
					resp := h.do(auth(req))

					require.Equal(t, http.StatusOK, resp.Code)

					var attempt map[string]any
					require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &attempt))
					assert.Equal(t, d.attemptID, attempt["id"])
					assert.Equal(t, d.destinationID, attempt["destination_id"])
					assert.NotContains(t, attempt, "destination")
				}
			})

			forEachDestinationAuth(t, d.name+" keeps its events on the event routes", func(t *testing.T, h *apiTest, auth destinationAuth) {
				setup(t, h)

				req := httptest.NewRequest(http.MethodGet, "/api/v1/events?destination_id="+d.destinationID, nil)
				resp := h.do(auth(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var result apirouter.EventPaginatedResult
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
				require.Len(t, result.Models, 1)
				assert.Equal(t, d.eventID, result.Models[0].ID)

				req = httptest.NewRequest(http.MethodGet, "/api/v1/events/"+d.eventID, nil)
				resp = h.do(auth(req))

				require.Equal(t, http.StatusOK, resp.Code)

				var event apirouter.APIEvent
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &event))
				assert.Equal(t, d.eventID, event.ID)
			})
		}
	})

	t.Run("no auth returns 401", func(t *testing.T) {
		h := newAPITest(t)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/attempts", nil)
		resp := h.do(req)

		require.Equal(t, http.StatusUnauthorized, resp.Code)
	})
}
