package mcpevents

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeliveryErrorCategory(t *testing.T) {
	tests := []struct {
		code string
		want string
	}{
		{"400", ReasonHTTP4xx},
		{"401", ReasonHTTP4xx},
		{"404", ReasonHTTP4xx},
		{"429", ReasonHTTP4xx},
		{"499", ReasonHTTP4xx},
		{"500", ReasonHTTP5xx},
		{"503", ReasonHTTP5xx},
		{"599", ReasonHTTP5xx},
		{"timeout", ReasonTimeout},
		{"tls_error", ReasonTLSError},
		{"connection_refused", ReasonConnectionRefused},
		{"dns_error", ReasonConnectionRefused},
		{"connection_reset", ReasonConnectionRefused},
		{"network_unreachable", ReasonConnectionRefused},
		{"network_error", ReasonConnectionRefused},
		{"address_not_allowed", ReasonConnectionRefused},
		// Not a callback failure, or not a 4xx or 5xx.
		{"ERR", ""},
		{"payload_too_large", ""},
		{"302", ""},
		{"200", ""},
		{"399", ""},
		{"600", ""},
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			assert.Equal(t, tt.want, DeliveryErrorCategory(tt.code))
		})
	}
}
