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

// Codes of failed attempts that never reached the callback: Outpost could not
// build, sign or size the request. They describe Outpost's side, not the
// callback's, so they fit no lastError category.
const (
	// CodeLocalFailure is the code the MCP destination and the destination
	// registry store when the request could not be built or signed.
	CodeLocalFailure = "ERR"
	// CodePayloadTooLarge is the code the MCP destination stores when the
	// event envelope is over the size limit.
	CodePayloadTooLarge = "payload_too_large"
)

// DeliveryErrorCategory maps the code of a failed delivery attempt to a
// deliveryStatus.lastError category. The code is what the MCP destination
// stores on the attempt: the HTTP status the callback answered with, the
// network error class when the request never got an answer, or a local
// failure code when the request was never sent.
//
// Any code that is not a number and not a local failure code is a network
// error class, and timeout and tls_error keep their own category. Every other
// class (dns_error, connection_reset, network_unreachable, network_error,
// address_not_allowed, protocol_error, unknown, and any class added to the
// classifiers later) is reported as connection_refused, as ClassifyRequestError
// does for everything that is neither a timeout nor a TLS failure.
//
// It returns "" when the code fits no category: a local failure code, or an
// HTTP status that is neither 4xx nor 5xx. It reads only the code, never a
// response body, header or status line.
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
	case "", CodeLocalFailure, CodePayloadTooLarge:
		return ""
	case ReasonTimeout, ReasonTLSError:
		return code
	}
	return ReasonConnectionRefused
}
