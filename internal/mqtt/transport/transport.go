// Package transport defines Courier's internal boundary with its MQTT drivers.
package transport

import (
	"context"
	"errors"
	"time"
)

// ErrConnectTimeout is the readiness wait expiring, not an error from a broker attempt.
var ErrConnectTimeout = errors.New("MQTT connection readiness wait timed out")

// Connection carries encoded packets. Courier owns the application codecs, middleware, and connection selection.
type Connection interface {
	Connect(context.Context) error
	Disconnect(time.Duration)
	IsConnected() bool
	Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error
	Subscribe(ctx context.Context, topic string, qos byte, handler MessageHandler) error
	SubscribeMultiple(ctx context.Context, filters map[string]byte, handler MessageHandler) error
	Unsubscribe(ctx context.Context, topics ...string) error
}

// Properties are the MQTT v5 properties of a PUBLISH packet. MQTT v3.1.1 connections ignore them.
type Properties struct {
	UserProperties  map[string]string
	ContentType     string
	ResponseTopic   string
	CorrelationData []byte
}

// PropertyPublisher is implemented by connections that can send PUBLISH properties.
type PropertyPublisher interface {
	PublishWithProperties(
		ctx context.Context, topic string, qos byte, retained bool, payload []byte, props *Properties,
	) error
}

// Delivery is the part of an incoming PUBLISH that Courier exposes to a handler.
type Delivery struct {
	Topic     string
	Payload   []byte
	PacketID  uint16
	QoS       byte
	Duplicate bool
	Retained  bool
	// Properties is nil unless the connection is MQTT v5 and the publisher sent any.
	Properties *Properties
	// Ack acknowledges this delivery. It is set only for QoS 1 and 2 deliveries on a connection with manual
	// acknowledgement enabled, and is safe to call more than once. Every handler that received the delivery
	// must call it before the packet is acknowledged to the broker.
	Ack func()
}

// MessageHandler receives an incoming delivery on one connection.
type MessageHandler func(Delivery)

// SubscriptionApplied reports whether the operation succeeded for a filter, even if other filters failed.
func SubscriptionApplied(err error, topic string) bool {
	if err == nil {
		return true
	}

	var partial interface{ Applied(string) bool }

	return errors.As(err, &partial) && partial.Applied(topic)
}
