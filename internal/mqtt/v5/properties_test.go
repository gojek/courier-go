package mqttv5

import (
	"context"
	"math"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/stretchr/testify/require"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

func TestV5_PublishPropertyLength(t *testing.T) {
	max := strings.Repeat("x", math.MaxUint16)
	over := max + "x"
	p, err := packetProperties(&transport.Properties{CorrelationData: []byte(max)})
	require.NoError(t, err)
	require.Len(t, p.CorrelationData, math.MaxUint16)

	client := New(Options{})
	for name, props := range map[string]transport.Properties{
		"Content Type":     {ContentType: over},
		"Response Topic":   {ResponseTopic: over},
		"Correlation Data": {CorrelationData: []byte(over)},
		"User Property":    {UserProperties: map[string]string{"key": over}},
		"oversized key":    {UserProperties: map[string]string{over: "value"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := client.PublishWithProperties(context.Background(), "test/topic", 0, false, nil, &props)
			require.ErrorContains(t, err, "exceeds 65535 bytes")
		})
	}

	p, err = packetProperties(&transport.Properties{})
	require.NoError(t, err)
	require.Nil(t, p)
}

func TestV5_CorrelationDataBelongsToEachDelivery(t *testing.T) {
	src := &paho.PublishProperties{CorrelationData: []byte{1, 2}}
	deliveryProperties(src).CorrelationData[0] = 9
	require.Equal(t, []byte{1, 2}, deliveryProperties(src).CorrelationData)
	require.Nil(t, deliveryProperties(nil))
}

func TestV5_PublishReportsDeadlineWhileWaitingForConnection(t *testing.T) {
	client := New(Options{
		Server:               &url.URL{Scheme: "tcp", Host: "127.0.0.1:1"},
		ClientID:             t.Name(),
		AutoReconnect:        true,
		ConnectRetry:         true,
		ConnectRetryInterval: time.Hour,
		ConnectTimeout:       50 * time.Millisecond,
	})
	t.Cleanup(func() { client.Disconnect(100 * time.Millisecond) })

	_ = client.Connect(context.Background()) // The wait times out, the manager keeps retrying.

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	require.ErrorIs(t, client.Publish(ctx, "test/topic", 0, false, nil), context.DeadlineExceeded)
}
