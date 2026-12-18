package courier

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

func TestMessage_Ack(t *testing.T) {
	m := NewMessageWithDecoder(nil)
	m.Ack()

	acked := false
	m.ack = func() { acked = true }
	m.Ack()

	assert.True(t, acked)
}

func TestNewMessageWithDecoderAndAck(t *testing.T) {
	acked := false
	m := NewMessageWithDecoderAndAck(nil, func() { acked = true })
	m.Ack()
	assert.True(t, acked)

	nilAckMsg := NewMessageWithDecoderAndAck(nil, nil)
	nilAckMsg.Ack()
}

func TestMessage_V5Fields(t *testing.T) {
	c, err := NewClient(WithAddress("127.0.0.1", 1883))
	require.NoError(t, err)

	var got *Message

	cb := callbackWrapper(c, "id", func(_ context.Context, _ PubSub, m *Message) { got = m })

	cb(transport.Delivery{Topic: "t", Payload: []byte(`"body"`), QoS: 1, Properties: &transport.Properties{
		UserProperties:  map[string]string{"a": "b"},
		ContentType:     "application/json",
		ResponseTopic:   "reply",
		CorrelationData: []byte("id"),
	}})

	assert.Equal(t, map[string]string{"a": "b"}, got.UserProperties)
	assert.Equal(t, "application/json", got.ContentType)
	assert.Equal(t, "reply", got.ResponseTopic)
	assert.Equal(t, []byte("id"), got.CorrelationData)

	var body string
	require.NoError(t, got.DecodePayload(&body))
	assert.Equal(t, "body", body)

	cb(transport.Delivery{Topic: "t", Payload: []byte(`"body"`)})
	assert.Nil(t, got.UserProperties)
	assert.Empty(t, got.UserProperties["missing"])
	assert.Empty(t, got.ContentType)
}
