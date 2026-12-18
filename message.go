package courier

// Message represents the entity that is being relayed via the courier MQTT brokers from Publisher(s) to Subscriber(s).
type Message struct {
	ID        int
	Topic     string
	Duplicate bool
	Retained  bool
	QoS       QOSLevel

	// MQTT v5 only, empty when the connection uses MQTT v3.1.1 or the publisher did not set them.
	// UserProperties keeps the last value for a repeated key.
	UserProperties  map[string]string
	ContentType     string
	ResponseTopic   string
	CorrelationData []byte

	payloadDecoder Decoder
	ack            func()
}

// NewMessageWithDecoder is a helper to create Message, ideally payloadDecoder should not be mutated once created.
func NewMessageWithDecoder(
	payloadDecoder Decoder,
) *Message {
	return NewMessageWithDecoderAndAck(payloadDecoder, nil)
}

// NewMessageWithDecoderAndAck creates a Message with a payload decoder and acknowledgement callback.
func NewMessageWithDecoderAndAck(payloadDecoder Decoder, ack func()) *Message {
	return &Message{
		payloadDecoder: payloadDecoder,
		ack:            ack,
	}
}

// Ack acknowledges this handler's MQTT v5 QoS 1 or 2 delivery with WithAutoAckDisabled(true).
// It is safe to call more than once for the same delivery. All matching handlers must acknowledge
// before the packet can be acknowledged on the wire, in receive order on that connection.
// For other deliveries Ack is a no-op. For a manually constructed Message it calls the supplied callback, if any.
func (m *Message) Ack() {
	if m.ack != nil {
		m.ack()
	}
}

// DecodePayload can decode the message payload bytes into the desired object.
func (m *Message) DecodePayload(v interface{}) error {
	return m.payloadDecoder.Decode(v)
}
