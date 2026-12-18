// Package otelcourier instruments the github.com/gojek/courier-go package.
//
// With MQTT v5, the publisher middleware injects the configured propagator's fields into native MQTT User
// Properties (for example, traceparent and tracestate with propagation.TraceContext). Subscriber callbacks
// extract them from courier.Message.UserProperties. This works without changing the payload.
//
// The legacy propagation.TextMapCarrier payload path still works on both MQTT versions. If a
// WithTextMapCarrierExtractFunc is configured, its carrier is extracted after native User Properties.
// When both supply a valid trace parent, the legacy carrier wins. MQTT v3.1.1 has no User Properties
// and uses only the legacy carrier path.
package otelcourier // import "github.com/gojek/courier-go/otelcourier"
