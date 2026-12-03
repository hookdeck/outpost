package destwebhook

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry/metadata"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// renderedFormatter exposes only Format, so a manager using it renders the
// whole template and signs the result.
type renderedFormatter struct {
	f SignatureFormatter
}

func (r renderedFormatter) Format(c SignaturePayload) (string, error) {
	return r.f.Format(c)
}

// pieceTemplates are content templates covering both paths. The first group
// is signed piece by piece; the rest are rendered.
var pieceTemplates = map[string]string{
	"default":             DefaultSignatureContentTmpl,
	"standard":            StandardSignatureContentTmpl,
	"timestamp and body":  "{{.Timestamp.Unix}}.{{.Body}}",
	"body twice":          "{{.Body}}|{{.Body}}",
	"no body":             "{{.EventID}}:{{.Topic}}",
	"body then fields":    "{{.Body}}{{.Topic}}",
	"funcs on fields":     "{{.EventID | upper}}.{{.Body}}",
	"default fn":          `{{default "x" .Topic}}.{{.Body}}`,
	"parenthesized pipes": `{{(.EventID | lower)}}.{{.Body}}`,
	"chained method":      `{{(.Timestamp.UTC).Format "2006-01-02T15:04:05Z07:00"}}.{{.Body}}`,
	"bare timestamp":      "{{.Timestamp}}.{{.Body}}",
	"trim markers":        "{{- .EventID -}} . {{- .Body -}}",
	"comment":             "{{/* signed */}}{{.Body}}",
	"literals":            `{{"a"}}{{1}}{{true}}{{printf "%s-%d" .Topic 7}}{{.Body}}`,
	"nested pipes":        `{{print (replace "." "-" .Topic) (.EventID | b64enc)}}{{.Body}}`,
	"upper body":          "{{.Body | upper}}",
	"b64 body":            "{{.EventID}}.{{.Body | b64enc}}",
	"trimmed body":        "{{trim .Body}}",
	"len of body":         "{{len .Body}}.{{.Body}}",
	"body field chain":    "{{(.Body)}}",
	"conditional on body": "{{if .Body}}{{.Body}}{{else}}empty{{end}}",
	"conditional on id":   "{{if .EventID}}{{.EventID}}{{end}}.{{.Body}}",
	"variable":            "{{$b := .Body}}{{$b}}",
	"root variable":       "{{$.EventID}}.{{.Body}}",
	"whole payload":       "{{.}}",
	"defined template":    `{{define "b"}}{{.Body}}{{end}}{{template "b" .}}`,
	"missing field":       "{{.Nope}}",
	"failing index":       "{{index .EventID 99}}.{{.Body}}",
	"failing slice":       "{{.Body}}.{{slice .Topic 5 1}}",
}

var pieceBodies = map[string]string{
	"empty":   "",
	"json":    `{"a":1,"b":"two"}`,
	"unicode": `{"n":"héllo ☃ 日本"}`,
	"1 MB":    strings.Repeat(`{"k":"v"},`, 100_000),
}

func pieceSecretSets(now time.Time) map[string][]WebhookSecret {
	expired := now.Add(-time.Hour)
	later := now.Add(time.Hour)
	return map[string][]WebhookSecret{
		"single": {
			{Key: "current-secret", CreatedAt: now.Add(-time.Hour)},
		},
		"rotating": {
			{Key: "current-secret", CreatedAt: now.Add(-time.Hour)},
			{Key: "previous-secret", CreatedAt: now.Add(-2 * time.Hour), InvalidAt: &later},
			{Key: "older-secret", CreatedAt: now.Add(-3 * time.Hour)},
			{Key: "expired-secret", CreatedAt: now.Add(-4 * time.Hour), InvalidAt: &expired},
			{Key: "outside-window", CreatedAt: now.Add(-48 * time.Hour)},
		},
		"all expired": {
			{Key: "current-secret", CreatedAt: now.Add(-time.Hour), InvalidAt: &expired},
			{Key: "previous-secret", CreatedAt: now.Add(-2 * time.Hour), InvalidAt: &expired},
		},
	}
}

var pieceAlgos = map[string]func() SigningAlgorithm{
	"sha256": func() SigningAlgorithm { return NewHmacSHA256() },
	"sha1":   func() SigningAlgorithm { return NewHmacSHA1() },
	"md5":    func() SigningAlgorithm { return NewHmacMD5() },
}

var pieceEncoders = map[string]SignatureEncoder{
	"hex":    HexEncoder{},
	"base64": Base64Encoder{},
}

func newPieceManager(t testing.TB, secrets []WebhookSecret, f SignatureFormatter, algo SigningAlgorithm, enc SignatureEncoder) *SignatureManager {
	t.Helper()
	header, err := NewHeaderFormatter(DefaultSignatureHeaderTmpl)
	require.NoError(t, err)
	return NewSignatureManager(secrets,
		WithSignatureFormatter(f),
		WithHeaderFormatter(header),
		WithAlgorithm(algo),
		WithEncoder(enc))
}

func TestSignatureManager_PiecesMatchRendered(t *testing.T) {
	t.Parallel()

	now := time.Now()
	for sn, secrets := range pieceSecretSets(now) {
		for tn, tmpl := range pieceTemplates {
			formatter, err := NewSignatureFormatter(tmpl)
			require.NoError(t, err, tn)
			for bn, body := range pieceBodies {
				for an, algo := range pieceAlgos {
					for en, enc := range pieceEncoders {
						name := strings.Join([]string{sn, tn, bn, an, en}, "/")
						payload := SignaturePayload{EventID: "evt_Ab1", Topic: "user.created", Timestamp: now, Body: body}

						want, wantErr := newPieceManager(t, secrets, renderedFormatter{formatter}, algo(), enc).GenerateSignatures(payload)
						got, gotErr := newPieceManager(t, secrets, formatter, algo(), enc).generateSignatures(payload, []byte(body))
						assert.Equal(t, want, got, name)
						if wantErr == nil {
							assert.NoError(t, gotErr, name)
						} else if assert.Error(t, gotErr, name) {
							assert.Equal(t, wantErr.Error(), gotErr.Error(), name)
						}

						// Signed piece by piece, the body comes from the raw
						// bytes, so an empty Body string doesn't change it.
						if formatter.pieces != nil {
							payload.Body = ""
							got, gotErr = newPieceManager(t, secrets, formatter, algo(), enc).generateSignatures(payload, []byte(body))
							assert.Equal(t, want, got, name+"/no body string")
							assert.Equal(t, wantErr == nil, gotErr == nil, name+"/no body string")
						}
					}
				}
			}
		}
	}
}

func TestSignatureFormatter_Pieces(t *testing.T) {
	t.Parallel()

	pieced := []string{
		"default", "standard", "timestamp and body", "body twice", "no body",
		"body then fields", "funcs on fields", "default fn", "parenthesized pipes",
		"chained method", "bare timestamp", "trim markers", "comment", "literals",
		"nested pipes", "failing index", "failing slice",
	}
	rendered := []string{
		"upper body", "b64 body", "trimmed body", "len of body", "body field chain",
		"conditional on body", "conditional on id", "variable", "root variable",
		"whole payload", "defined template", "missing field",
	}
	require.Len(t, pieceTemplates, len(pieced)+len(rendered), "classify every template")
	for _, name := range pieced {
		f, err := NewSignatureFormatter(pieceTemplates[name])
		require.NoError(t, err)
		assert.NotNil(t, f.pieces, name)
	}
	for _, name := range rendered {
		f, err := NewSignatureFormatter(pieceTemplates[name])
		require.NoError(t, err)
		assert.Nil(t, f.pieces, name)
	}
}

// A custom algorithm can't be fed piece by piece, so it gets the rendered
// content as before.
func TestSignatureManager_CustomAlgorithmGetsRenderedContent(t *testing.T) {
	t.Parallel()

	formatter, err := NewSignatureFormatter(StandardSignatureContentTmpl)
	require.NoError(t, err)
	require.NotNil(t, formatter.pieces)

	algo := &recordingAlgo{}
	now := time.Unix(1700000000, 0)
	sm := newPieceManager(t, []WebhookSecret{{Key: "k", CreatedAt: now}}, formatter, algo, HexEncoder{})
	_, err = sm.generateSignatures(SignaturePayload{EventID: "evt_1", Timestamp: now, Body: "{}"}, []byte("{}"))
	require.NoError(t, err)
	assert.Equal(t, []string{"evt_1.1700000000.{}"}, algo.contents)
}

type recordingAlgo struct{ contents []string }

func (a *recordingAlgo) Sign(key, content string, _ SignatureEncoder) string {
	a.contents = append(a.contents, content)
	return "sig"
}
func (a *recordingAlgo) Verify(string, string, string, SignatureEncoder) bool { return false }
func (a *recordingAlgo) Name() string                                         { return "recording" }

// The publisher signs the primary and the compat scheme from the raw body;
// both headers must match what rendering the templates gives.
func TestWebhookPublisher_PiecesMatchRenderedWithCompat(t *testing.T) {
	t.Parallel()

	for tn, tmpl := range map[string]string{
		"default":  DefaultSignatureContentTmpl,
		"standard": StandardSignatureContentTmpl,
		"rendered": "{{.EventID}}.{{.Timestamp.Unix}}.{{.Body | trim}}",
	} {
		t.Run(tn, func(t *testing.T) {
			t.Parallel()

			provider, err := New(metadata.NewMetadataLoader(""), nil,
				WithHeaderPrefix(DefaultHeaderPrefix),
				WithSignatureContentTemplate(tmpl),
				WithSignatureHeaderTemplate(DefaultSignatureHeaderTmpl),
				WithSignatureEncoding(DefaultEncoding),
				WithSignatureAlgorithm(DefaultAlgorithm),
				WithSigningSecretTemplate(DefaultSigningSecretTmpl),
				WithCompatSignature(&CompatSignatureConfig{
					SignatureHeaderName:      "webhook-signature",
					SignatureContentTemplate: tmpl,
					SignatureHeaderTemplate:  StandardSignatureHeaderTmpl,
					SignatureEncoding:        "base64",
					SignatureAlgorithm:       "hmac-sha1",
					Headers: map[string]string{
						"webhook-id":        "{{.EventID}}",
						"webhook-timestamp": "{{.Timestamp.Unix}}",
					},
				}),
			)
			require.NoError(t, err)

			now := time.Now()
			invalidAt := now.Add(time.Hour).Format(time.RFC3339)
			dest := models.Destination{
				ID: "dest", TenantID: "tenant", Type: "webhook", Topics: []string{"*"},
				Config: map[string]string{"url": "http://localhost:8080/webhook"},
				Credentials: map[string]string{
					"secret":                     "current-secret",
					"previous_secret":            "previous-secret",
					"previous_secret_invalid_at": invalidAt,
				},
				CreatedAt: now, UpdatedAt: now,
			}
			pub, err := provider.CreatePublisher(context.Background(), &dest)
			require.NoError(t, err)
			defer pub.Close()
			wp := pub.(*WebhookPublisher)

			data := `{"n":"héllo","list":[1,2,3]}`
			event := models.Event{ID: "evt_1", Topic: "user.created", Data: []byte(data)}
			req, err := wp.Format(context.Background(), &event)
			require.NoError(t, err)
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, data, string(body))

			unix, err := strconv.ParseInt(req.Header.Get("webhook-timestamp"), 10, 64)
			require.NoError(t, err)
			payload := SignaturePayload{EventID: event.ID, Topic: event.Topic, Timestamp: time.Unix(unix, 0), Body: data}

			for _, c := range []struct {
				header string
				sm     *SignatureManager
			}{
				{"x-outpost-signature", wp.sm},
				{"webhook-signature", wp.compatSM},
			} {
				ref := NewSignatureManager(c.sm.secrets,
					WithSignatureFormatter(renderedFormatter{c.sm.sigFormatter}),
					WithHeaderFormatter(c.sm.headerFormatter),
					WithAlgorithm(c.sm.algorithm),
					WithEncoder(c.sm.encoder))
				want, err := ref.GenerateSignatureHeader(payload)
				require.NoError(t, err)
				require.NotEmpty(t, want)
				assert.Equal(t, want, req.Header.Get(c.header), c.header)
			}
		})
	}
}

func FuzzSignaturePieces(f *testing.F) {
	for _, tmpl := range pieceTemplates {
		f.Add(tmpl, []byte(`{"a":1}`))
	}
	f.Add("{{.Body}}", []byte("\xff\xfe invalid utf-8"))
	f.Add("{{.EventID}}.{{.Timestamp.Unix}}.{{.Body}}", []byte(""))

	now := time.Unix(1700000000, 123456789)
	secrets := []WebhookSecret{
		{Key: "current-secret", CreatedAt: now.Add(-time.Hour)},
		{Key: "previous-secret", CreatedAt: now.Add(-2 * time.Hour)},
	}
	f.Fuzz(func(t *testing.T, tmpl string, body []byte) {
		formatter, err := NewSignatureFormatter(tmpl)
		if err != nil || formatter.pieces == nil {
			t.Skip()
		}
		for _, algo := range []SigningAlgorithm{NewHmacSHA256(), NewHmacMD5()} {
			payload := SignaturePayload{EventID: "evt_Ab1", Topic: "user.created", Timestamp: now, Body: string(body)}

			want, wantErr := newPieceManager(t, secrets, renderedFormatter{formatter}, algo, Base64Encoder{}).GenerateSignatures(payload)
			got, gotErr := newPieceManager(t, secrets, formatter, algo, Base64Encoder{}).generateSignatures(payload, body)
			if (wantErr == nil) != (gotErr == nil) || (wantErr != nil && wantErr.Error() != gotErr.Error()) {
				t.Fatalf("template %q: errors differ: rendered %v, pieces %v", tmpl, wantErr, gotErr)
			}
			if !assert.ObjectsAreEqual(want, got) {
				t.Fatalf("template %q body %q: rendered %v, pieces %v", tmpl, body, want, got)
			}
		}
	})
}

func newBodyStringPublisher(t testing.TB, content string, compat *CompatSignatureConfig) *WebhookPublisher {
	t.Helper()
	opts := []Option{
		WithHeaderPrefix(DefaultHeaderPrefix),
		WithSignatureContentTemplate(content),
		WithSignatureHeaderTemplate(DefaultSignatureHeaderTmpl),
		WithSignatureEncoding(DefaultEncoding),
		WithSignatureAlgorithm(DefaultAlgorithm),
		WithSigningSecretTemplate(DefaultSigningSecretTmpl),
	}
	if compat != nil {
		opts = append(opts, WithCompatSignature(compat))
	}
	provider, err := New(metadata.NewMetadataLoader(""), nil, opts...)
	require.NoError(t, err)
	now := time.Now()
	dest := models.Destination{
		ID: "dest", TenantID: "tenant", Type: "webhook", Topics: []string{"*"},
		Config:      map[string]string{"url": "http://localhost:8080/webhook"},
		Credentials: map[string]string{"secret": "current-secret"},
		CreatedAt:   now, UpdatedAt: now,
	}
	pub, err := provider.CreatePublisher(context.Background(), &dest)
	require.NoError(t, err)
	t.Cleanup(func() { pub.Close() })
	return pub.(*WebhookPublisher)
}

func compatWithHeaders(content string, headers map[string]string) *CompatSignatureConfig {
	return &CompatSignatureConfig{
		SignatureHeaderName:      "webhook-signature",
		SignatureContentTemplate: content,
		SignatureHeaderTemplate:  StandardSignatureHeaderTmpl,
		SignatureEncoding:        "base64",
		SignatureAlgorithm:       "hmac-sha256",
		Headers:                  headers,
	}
}

func TestWebhookPublisher_BodyStringOnlyWhenRead(t *testing.T) {
	t.Parallel()

	standardHeaders := map[string]string{
		"webhook-id":        "{{.EventID}}",
		"webhook-timestamp": "{{.Timestamp.Unix}}",
	}
	cases := []struct {
		name    string
		content string
		compat  *CompatSignatureConfig
		want    bool
	}{
		{"default", DefaultSignatureContentTmpl, nil, false},
		{"standard", StandardSignatureContentTmpl, nil, false},
		{"standard compat", DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, standardHeaders), false},
		{"rendered content", "{{.Body | trim}}", nil, true},
		{"rendered compat content", DefaultSignatureContentTmpl, compatWithHeaders("{{len .Body}}", standardHeaders), true},
		{"compat header reads body", DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, map[string]string{"x-body": "{{.Body}}"}), true},
		{"compat header prints payload", DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, map[string]string{"x-all": "{{.}}"}), true},
		{"compat header uses a variable", DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, map[string]string{"x-v": "{{$.EventID}}"}), true},
		{"compat header with a condition", DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, map[string]string{"x-c": "{{if .EventID}}y{{end}}"}), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, c.want, newBodyStringPublisher(t, c.content, c.compat).bodyString)
		})
	}
}

func TestWebhookPublisher_HeaderTemplatesStillGetTheBody(t *testing.T) {
	t.Parallel()

	wp := newBodyStringPublisher(t, DefaultSignatureContentTmpl, compatWithHeaders(StandardSignatureContentTmpl, map[string]string{
		"x-body":   "{{.Body}}",
		"x-length": "{{len .Body}}",
	}))
	data := `{"a":"b"}`
	req, err := wp.Format(context.Background(), &models.Event{ID: "evt_1", Topic: "t", Data: []byte(data)})
	require.NoError(t, err)
	assert.Equal(t, data, req.Header.Get("x-body"))
	assert.Equal(t, strconv.Itoa(len(data)), req.Header.Get("x-length"))
}

// With the default and Standard Webhooks templates, formatting a request
// allocates nothing proportional to the body. Rendering would allocate several
// times its size, so the bound below has a wide margin either way.
func TestWebhookPublisher_FormatDoesNotCopyBody(t *testing.T) {
	if raceEnabled {
		t.Skip("race detector changes allocations")
	}
	data := []byte(`{"k":"` + strings.Repeat("v", 4<<20) + `"}`)
	for _, c := range []struct {
		name   string
		compat *CompatSignatureConfig
	}{
		{"default", nil},
		{"standard compat", compatWithHeaders(StandardSignatureContentTmpl, map[string]string{
			"webhook-id":        "{{.EventID}}",
			"webhook-timestamp": "{{.Timestamp.Unix}}",
		})},
	} {
		t.Run(c.name, func(t *testing.T) {
			wp := newBodyStringPublisher(t, DefaultSignatureContentTmpl, c.compat)
			event := &models.Event{ID: "evt_1", Topic: "t", Data: data}
			var formatErr error
			perCall := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := wp.Format(context.Background(), event); err != nil {
						formatErr = err
					}
				}
			}).AllocedBytesPerOp()
			require.NoError(t, formatErr)
			assert.Less(t, perCall, int64(len(data)/4), "bytes allocated per Format")
		})
	}
}
