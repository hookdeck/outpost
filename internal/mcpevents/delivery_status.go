package mcpevents

import (
	"strconv"
)

// lastError categories for failed deliveries, beyond the connection-level
// reasons in errors.go. They are fixed by the MCP Events spec.
const (
	ReasonHTTP4xx = "http_4xx"
	ReasonHTTP5xx = "http_5xx"
)

// DeliveryErrorCategory maps the code of a failed delivery attempt to a
// deliveryStatus.lastError category. The code is what the MCP destination
// stores on the attempt: the HTTP status the callback answered with, or the
// network error class when the request never got an answer.
//
// It returns "" when the code fits no category (a signing or envelope failure
// that never reached the callback, or an HTTP status that is neither 4xx nor
// 5xx), so the caller reports no lastError instead of a wrong one. It reads
// only the code, never a response body, header or status line.
func DeliveryErrorCategory(code string) string {
	if status, err := strconv.Atoi(code); err == nil {
		switch {
		case status >= 400 && status <= 499:
			return ReasonHTTP4xx
		case status >= 500 && status <= 599:
			return ReasonHTTP5xx
		}
		return ""
	}
	switch code {
	case ReasonTimeout, ReasonTLSError, ReasonConnectionRefused:
		return code
	// The other network classes of the request error classifier are reported
	// as connection_refused, as ClassifyRequestError does for everything that
	// is neither a timeout nor a TLS failure.
	case "dns_error", "connection_reset", "network_unreachable", "network_error", "address_not_allowed":
		return ReasonConnectionRefused
	}
	return ""
}
