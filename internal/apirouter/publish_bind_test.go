package apirouter_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	invalidJSONBody = `{"status":422,"message":"invalid JSON"}`
	dataObjectBody  = `{"status":422,"message":"validation error","data":["data must be a valid JSON object"]}`
)

func TestAPI_Publish_BodyBinding(t *testing.T) {
	t.Parallel()

	const valid = `{"tenant_id":"t1","data":{"a":1}}`
	cases := []struct {
		name   string
		body   string
		length int64 // 0 = declared from body, -1 = undeclared
		accept bool
		status int
		want   string
	}{
		{name: "valid", body: valid, accept: true},
		{name: "valid undeclared length", body: valid, length: -1, accept: true},
		{name: "whitespace around", body: " \n{\"tenant_id\":\"t1\",\"data\":{ \"a\" : 1 }}\n ", accept: true},
		{name: "trailing value is ignored", body: valid + ` {"x":`, accept: true},
		{name: "trailing garbage is ignored", body: valid + `x`, accept: true},
		{name: "trailing garbage is ignored undeclared", body: valid + ` garbage`, length: -1, accept: true},
		{name: "trailing value after a type error", body: `{"tenant_id":5,"data":{}} {"x":`, want: invalidJSONBody},
		{name: "empty body", body: ``, want: invalidJSONBody},
		{name: "empty body undeclared", body: ``, length: -1, want: invalidJSONBody},
		{name: "whitespace only", body: " \n ", want: invalidJSONBody},
		{name: "malformed JSON", body: `{"tenant_id":`, want: invalidJSONBody},
		{name: "malformed JSON in the middle", body: `{"tenant_id":x,"data":{}}`, want: invalidJSONBody},
		{name: "not an object", body: `[1,2]`, want: invalidJSONBody},
		{name: "string body", body: `"x"`, want: invalidJSONBody},
		{name: "null body", body: `null`, want: `{"status":422,"message":"validation error","data":["tenant_id is required","data is required"]}`},
		{name: "tenant_id wrong type", body: `{"tenant_id":5,"data":{}}`, want: invalidJSONBody},
		{name: "tenant_id missing", body: `{"data":{}}`, want: `{"status":422,"message":"validation error","data":["tenant_id is required"]}`},
		{name: "metadata wrong type", body: `{"tenant_id":"t1","data":{},"metadata":{"k":{"x":1}}}`, want: invalidJSONBody},
		{name: "eligible_for_retry wrong type", body: `{"tenant_id":"t1","data":{},"eligible_for_retry":"yes"}`, want: invalidJSONBody},
		{name: "time wrong format", body: `{"tenant_id":"t1","data":{},"time":"yesterday"}`, want: `{"status":422,"message":"invalid timestamp \"yesterday\": expected RFC3339 (e.g. 2024-01-15T09:30:00Z or 2024-01-15T09:30:00.123Z)"}`},
		{name: "time wrong type", body: `{"tenant_id":"t1","data":{},"time":5}`, want: invalidJSONBody},
		{name: "data null", body: `{"tenant_id":"t1","data":null}`, want: dataObjectBody},
		{name: "data missing", body: `{"tenant_id":"t1"}`, want: `{"status":422,"message":"validation error","data":["data is required"]}`},
		{name: "data string", body: `{"tenant_id":"t1","data":"x"}`, want: dataObjectBody},
		{name: "data array", body: `{"tenant_id":"t1","data":[{}]}`, want: dataObjectBody},
		{name: "data number", body: `{"tenant_id":"t1","data":5}`, want: dataObjectBody},
		{name: "data truncated", body: `{"tenant_id":"t1","data":{"a":`, want: invalidJSONBody},
		{name: "data key in another case", body: `{"tenant_id":"t1","DATA":{"a":1}}`, accept: true},
		{name: "declared over the limit", body: strings.Repeat("x", 2048), status: http.StatusRequestEntityTooLarge, want: tooLargeBody},
		{name: "undeclared complete value then bytes over the limit", body: valid + strings.Repeat(" ", 2048), length: -1, status: http.StatusRequestEntityTooLarge, want: tooLargeBody},
		{name: "undeclared incomplete value over the limit", body: `{"tenant_id":"t1","data":{"a":"` + strings.Repeat("x", 2048), length: -1, status: http.StatusRequestEntityTooLarge, want: tooLargeBody},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAPITest(t, withMaxEventSizeBytes(1024))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/publish", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.length != 0 {
				req.ContentLength = tc.length
			}
			resp := h.do(h.withAPIKey(req))
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			if tc.accept {
				require.Equal(t, http.StatusAccepted, resp.Code, string(got))
				require.Len(t, h.eventHandler.calls, 1)
				assert.Equal(t, "t1", h.eventHandler.calls[0].TenantID)
				return
			}
			status := tc.status
			if status == 0 {
				status = http.StatusUnprocessableEntity
			}
			require.Equal(t, status, resp.Code, string(got))
			require.Empty(t, h.eventHandler.calls)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

func TestAPI_Publish_NilAndEmptyBody(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		body io.ReadCloser
		want string
	}{
		"no body":  {http.NoBody, invalidJSONBody},
		"nil body": {nil, `{"status":422,"message":"invalid request"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newAPITest(t)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/publish", nil)
			req.Body = tc.body
			req.Header.Set("Content-Type", "application/json")
			resp := h.do(h.withAPIKey(req))
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusUnprocessableEntity, resp.Code, string(got))
			require.Empty(t, h.eventHandler.calls)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

func TestAPI_Publish_PreservesLargeDataBytes(t *testing.T) {
	t.Parallel()

	data := `{ "k" : "` + strings.Repeat("é<&>", 200_000) + `",  "z":1,"a":2 }`
	body := `{"tenant_id":"t1","topic":"a","data":` + data + `}`
	for name, length := range map[string]int64{"declared length": 0, "undeclared length": -1} {
		t.Run(name, func(t *testing.T) {
			h := newAPITest(t)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/publish", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if length != 0 {
				req.ContentLength = length
			}
			resp := h.do(h.withAPIKey(req))
			require.Equal(t, http.StatusAccepted, resp.Code)
			require.Len(t, h.eventHandler.calls, 1)
			assert.Equal(t, data, string(h.eventHandler.calls[0].Data))
		})
	}
}
