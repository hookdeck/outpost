package apirouter_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/gin-gonic/gin"
	"github.com/hookdeck/outpost/internal/apirouter"
	"github.com/hookdeck/outpost/internal/logging"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/hookdeck/outpost/internal/publishmq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// discardWriter is a ResponseWriter that keeps nothing but the status.
type discardWriter struct {
	header http.Header
	code   int
}

func (w *discardWriter) Header() http.Header         { return w.header }
func (w *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardWriter) WriteHeader(code int)        { w.code = code }

// recordingEventHandler accepts every event and keeps the last one's size.
type recordingEventHandler struct {
	calls   int
	dataLen int
}

func (h *recordingEventHandler) Handle(_ context.Context, event *models.Event) (*publishmq.HandleResult, error) {
	h.calls++
	h.dataLen = len(event.Data)
	return &publishmq.HandleResult{EventID: "evt_1"}, nil
}

// newPublishEngine serves only the publish handler behind the body limit, so
// a measurement covers reading and decoding the request and little else.
func newPublishEngine(limit int64, handler *recordingEventHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(apirouter.ErrorHandlerMiddleware(), apirouter.RequestBodyLimitMiddleware(limit))
	engine.POST("/api/v1/publish", apirouter.NewPublishHandlers(logging.NewTestLogger(zap.NewNop()), handler).Ingest)
	return engine
}

// publishBody builds a publish request of exactly size bytes.
func publishBody(size int) []byte {
	const prefix = `{"tenant_id":"t1","topic":"a.b","data":{"k":"`
	const suffix = `"}}`
	return []byte(prefix + strings.Repeat("x", size-len(prefix)-len(suffix)) + suffix)
}

func TestPublish_ReadsBodyOnce(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocations")
	}

	const mib = 1 << 20
	cases := []struct {
		name     string
		size     int
		limit    int64
		maxRatio float64 // allocated bytes per request as a fraction of the payload
	}{
		{"1 MB", 1_000_000, mib, 1.5},
		// The body fills the presized buffer exactly: without room for
		// ReadFrom's minimum read the buffer would double.
		{"exactly 1 MiB", mib, mib, 1.5},
		// 1 + 2 + 4 MiB of buffer growth past the presize: about 2.47x.
		{"3 MB with a raised limit", 3_000_000, 8 * mib, 3.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := publishBody(tc.size)
			handler := &recordingEventHandler{}
			engine := newPublishEngine(tc.limit, handler)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/publish", nil)
			req.ContentLength = int64(len(body))
			reader := bytes.NewReader(body)
			w := &discardWriter{header: http.Header{}}

			perOp := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					reader.Reset(body)
					req.Body = io.NopCloser(reader)
					w.code = 0
					engine.ServeHTTP(w, req)
				}
			}).AllocedBytesPerOp()

			t.Logf("%d bytes/op, %.2fx the payload", perOp, float64(perOp)/float64(tc.size))
			require.Equal(t, http.StatusAccepted, w.code)
			require.NotZero(t, handler.calls)
			assert.Equal(t, tc.size-len(`{"tenant_id":"t1","topic":"a.b","data":`)-1, handler.dataLen)
			assert.Less(t, float64(perOp), tc.maxRatio*float64(tc.size), "bytes allocated per request")
		})
	}
}

// A declared length is a claim: a sender that never delivers it must not get
// the buffer for it.
func TestPublish_DeclaredLengthIsNotReserved(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocations")
	}

	const mib = 1 << 20
	handler := &recordingEventHandler{}
	engine := newPublishEngine(8*mib, handler)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/publish", nil)
	req.ContentLength = 5 * mib
	w := &discardWriter{header: http.Header{}}
	partial := []byte(`{"tenant_id"`)

	perOp := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(partial), iotest.ErrReader(io.ErrUnexpectedEOF)))
			w.code = 0
			engine.ServeHTTP(w, req)
		}
	}).AllocedBytesPerOp()

	t.Logf("%d bytes/op", perOp)
	require.Equal(t, http.StatusUnprocessableEntity, w.code)
	require.Zero(t, handler.calls)
	assert.Less(t, float64(perOp), 1.1*mib, "bytes allocated per request")
}
