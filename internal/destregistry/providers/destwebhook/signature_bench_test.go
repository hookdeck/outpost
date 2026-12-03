package destwebhook_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hookdeck/outpost/internal/destregistry/providers/destwebhook"
	"github.com/hookdeck/outpost/internal/models"
	"github.com/stretchr/testify/require"
)

var benchBody = `{"k":"` + strings.Repeat("v", 1<<20) + `"}`

func BenchmarkGenerateSignatures(b *testing.B) {
	for _, c := range []struct{ name, tmpl string }{
		{"default", destwebhook.DefaultSignatureContentTmpl},
		{"standard", destwebhook.StandardSignatureContentTmpl},
	} {
		b.Run(c.name, func(b *testing.B) {
			formatter, err := destwebhook.NewSignatureFormatter(c.tmpl)
			require.NoError(b, err)
			header, err := destwebhook.NewHeaderFormatter(destwebhook.DefaultSignatureHeaderTmpl)
			require.NoError(b, err)
			now := time.Now()
			sm := destwebhook.NewSignatureManager(
				[]destwebhook.WebhookSecret{{Key: "secret", CreatedAt: now}},
				destwebhook.WithSignatureFormatter(formatter),
				destwebhook.WithHeaderFormatter(header))
			payload := destwebhook.SignaturePayload{EventID: "evt_1", Topic: "t", Timestamp: now, Body: benchBody}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := sm.GenerateSignatures(payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkWebhookPublisherFormat(b *testing.B) {
	compat := &destwebhook.CompatSignatureConfig{
		SignatureHeaderName:      "webhook-signature",
		SignatureContentTemplate: destwebhook.StandardSignatureContentTmpl,
		SignatureHeaderTemplate:  destwebhook.StandardSignatureHeaderTmpl,
		SignatureEncoding:        "base64",
		SignatureAlgorithm:       "hmac-sha256",
		Headers: map[string]string{
			"webhook-id":        "{{.EventID}}",
			"webhook-timestamp": "{{.Timestamp.Unix}}",
		},
	}
	for _, c := range []struct {
		name string
		opts []destwebhook.Option
	}{
		{"default", nil},
		{"standard", []destwebhook.Option{destwebhook.WithSignatureContentTemplate(destwebhook.StandardSignatureContentTmpl)}},
		{"default with compat", []destwebhook.Option{destwebhook.WithCompatSignature(compat)}},
		{"standard with compat", []destwebhook.Option{
			destwebhook.WithSignatureContentTemplate(destwebhook.StandardSignatureContentTmpl),
			destwebhook.WithCompatSignature(compat),
		}},
	} {
		b.Run(c.name, func(b *testing.B) {
			provider, err := newTestProvider(c.opts...)
			require.NoError(b, err)
			destination := webhookDestination("test-secret")
			publisher, err := provider.CreatePublisher(context.Background(), &destination)
			require.NoError(b, err)
			defer publisher.Close()
			wp := publisher.(*destwebhook.WebhookPublisher)
			event := &models.Event{ID: "evt_1", Topic: "t", Data: []byte(benchBody)}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := wp.Format(context.Background(), event); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
