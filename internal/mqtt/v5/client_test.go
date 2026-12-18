package mqttv5

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

// capturePrinter records what was logged so a test can assert on it.
type capturePrinter struct {
	mu    sync.Mutex
	lines []string
}

func (c *capturePrinter) Println(v ...interface{}) {
	c.mu.Lock()
	c.lines = append(c.lines, fmt.Sprint(v...))
	c.mu.Unlock()
}

func (c *capturePrinter) Printf(format string, v ...interface{}) {
	c.mu.Lock()
	c.lines = append(c.lines, fmt.Sprintf(format, v...))
	c.mu.Unlock()
}

func (c *capturePrinter) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]string, len(c.lines))
	copy(out, c.lines)

	return out
}

func brokerOrSkip(t *testing.T) *url.URL {
	t.Helper()

	addr := os.Getenv("BROKER_ADDRESS")
	if addr == "" {
		addr = "localhost:1883"
	}

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Skipf("no MQTT broker at %s: %v", addr, err)
	}

	_ = conn.Close()

	return &url.URL{Scheme: "tcp", Host: addr}
}

func newTestClient(t *testing.T, broker *url.URL, clean bool) *Client {
	t.Helper()

	c := New(Options{
		Server: broker, ClientID: t.Name(), CleanStart: clean, KeepAlive: 30 * time.Second,
		ConnectTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	require.NoError(t, c.Connect(context.Background()))
	require.True(t, c.IsConnected())

	return c
}

func TestV5_PublishSubscribe(t *testing.T) {
	c := newTestClient(t, brokerOrSkip(t), true)
	ctx := context.Background()

	got := make(chan transport.Delivery, 1)
	require.NoError(t, c.Subscribe(ctx, "v5/test/+", 1, func(m transport.Delivery) { got <- m }))

	require.NoError(t, c.Publish(ctx, "v5/test/a", 1, false, []byte("hello")))

	select {
	case m := <-got:
		assert.Equal(t, "v5/test/a", m.Topic)
		assert.Equal(t, []byte("hello"), m.Payload)
		if m.Properties != nil {
			assert.Empty(t, m.Properties.UserProperties)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message not received")
	}

	require.NoError(t, c.Unsubscribe(ctx, "v5/test/+"))
}

func TestV5_PublishSubscribeWithProperties(t *testing.T) {
	c := newTestClient(t, brokerOrSkip(t), true)
	ctx := context.Background()

	got := make(chan transport.Delivery, 1)
	require.NoError(t, c.Subscribe(ctx, "v5/test/+", 1, func(m transport.Delivery) { got <- m }))

	require.NoError(t, c.PublishWithProperties(ctx, "v5/test/a", 1, false, []byte("hello"), &transport.Properties{
		UserProperties: map[string]string{"traceparent": "00-abc-def-01"},
		ContentType:    "text/plain",
	}))

	select {
	case m := <-got:
		assert.Equal(t, "v5/test/a", m.Topic)
		assert.Equal(t, []byte("hello"), m.Payload)
		require.NotNil(t, m.Properties)
		assert.Equal(t, map[string]string{"traceparent": "00-abc-def-01"}, m.Properties.UserProperties)
		assert.Equal(t, "text/plain", m.Properties.ContentType)
	case <-time.After(5 * time.Second):
		t.Fatal("message not received")
	}

	require.NoError(t, c.Unsubscribe(ctx, "v5/test/+"))
}

func TestV5_NotConnected(t *testing.T) {
	c := New(Options{})
	ctx := context.Background()

	assert.False(t, c.IsConnected())
	assert.ErrorIs(t, c.Publish(ctx, "a", 0, false, []byte("x")), ErrNotStarted)
	assert.ErrorIs(t, c.Unsubscribe(ctx, "a"), ErrNotStarted)
}

func TestV5_SubscribeBeforeConnectRegistersRoute(t *testing.T) {
	// A route registered before Connect sees whatever a resumed session already had
	// queued, instead of failing with ErrNotStarted; the wire SUBSCRIBE waits for Connect.
	c := New(Options{})

	require.NoError(t, c.Subscribe(context.Background(), "a/b", 1, func(transport.Delivery) {}))

	c.mu.Lock()
	_, ok := c.subs["a/b"]
	c.mu.Unlock()
	assert.True(t, ok, "the route must be registered even without a connection")
}

func TestV5_ConnectFailureWithoutRetry(t *testing.T) {
	client := New(Options{
		Server: &url.URL{Scheme: "tcp", Host: "127.0.0.1:1"}, ConnectTimeout: time.Second,
	})
	t.Cleanup(func() { client.Disconnect(time.Second) })
	var dialError *net.OpError
	require.ErrorAs(t, client.Connect(context.Background()), &dialError)
	first := client.manager
	recv(t, first.cm.Done(), "failed connection manager shutdown")

	require.ErrorAs(t, client.Connect(context.Background()), &dialError)
	require.NotSame(t, first, client.manager)
	recv(t, client.manager.cm.Done(), "second connection manager shutdown")
}

func TestV5_SessionExpiryAndCleanStart(t *testing.T) {
	m := &connectionManager{}
	cfg := New(Options{CleanStart: true, SessionExpiryInterval: 90 * time.Second}).config(m)

	assert.True(t, cfg.CleanStartOnInitialConnection)
	assert.EqualValues(t, 90, cfg.SessionExpiryInterval)

	cfg = New(Options{}).config(m)
	assert.False(t, cfg.CleanStartOnInitialConnection)
	assert.Zero(t, cfg.SessionExpiryInterval)

	cfg = New(Options{SessionExpiryInterval: 200 * 365 * 24 * time.Hour}).config(m)
	assert.EqualValues(t, uint32(math.MaxUint32), cfg.SessionExpiryInterval)

	cfg = New(Options{SessionExpiryInterval: -time.Second}).config(m)
	assert.Zero(t, cfg.SessionExpiryInterval)
}

func TestReconnectBackoff_InitialConnect(t *testing.T) {
	client := New(Options{ConnectRetryInterval: 5 * time.Second})
	backoff := client.reconnectBackoff(&connectionManager{})

	// v3 retries the first connection at a fixed interval, it does not back off
	assert.Equal(t, time.Duration(0), backoff(0))
	for _, attempt := range []int{1, 2, 10} {
		assert.Equal(t, 5*time.Second, backoff(attempt), "attempt %d", attempt)
	}

	assert.Equal(t, defaultConnectRetryInterval, New(Options{}).reconnectBackoff(&connectionManager{})(1))
}

func TestReconnectBackoff_AfterLoss(t *testing.T) {
	now := time.Now()
	nowFunc = func() time.Time { return now }

	t.Cleanup(func() { nowFunc = time.Now })

	client := New(Options{AutoReconnect: true, MaxReconnectInterval: 8 * time.Second})
	m := &connectionManager{ready: make(chan struct{})}
	close(m.ready)
	backoff := client.reconnectBackoff(m)

	// autopaho resets attempt to 0 on every CONNACK, so a flapping connection always asks for attempt 0
	for _, want := range []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		assert.Equal(t, want, backoff(0))

		now = now.Add(want)
	}

	// a connection that held starts over
	now = now.Add(time.Minute)
	assert.Equal(t, time.Duration(0), backoff(0))

	m.lastDelay = defaultMaxReconnectInterval

	assert.Equal(t, defaultMaxReconnectInterval, m.lossBackoff(0))
}

func TestV5_OnConnectError(t *testing.T) {
	calls := make(chan struct{}, 4)
	client := New(Options{AutoReconnect: true, OnReconnecting: func() { calls <- struct{}{} }})
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	m := &connectionManager{ctx: ctx, cancel: cancel, ready: make(chan struct{})}
	close(m.ready)
	client.manager = m
	client.up.Store(true)

	client.connectionLost(&connectionManager{}, errors.New("retired manager"))
	require.True(t, client.IsConnected())
	require.Empty(t, calls)

	cfg := client.config(m)
	client.connectionLost(m, errors.New("lost")) // The first retry.
	cfg.OnConnectError(errors.New("refused"))    // Then once per failed attempt.
	cfg.OnConnectError(errors.New("refused"))

	for i := 0; i < 3; i++ {
		recv(t, calls, "OnReconnecting")
	}

	assert.NoError(t, ctx.Err())
}

func TestV5_PublishWaitsForConnection(t *testing.T) {
	c := New(Options{
		Server: brokerOrSkip(t), ClientID: t.Name(), AutoReconnect: true, CleanStart: true,
		KeepAlive: 30 * time.Second, AckTimeout: 10 * time.Second,
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	_, err := c.startManager() // Publish without waiting for CONNACK.
	require.NoError(t, err)
	require.NoError(t, c.Publish(context.Background(), "v5/one", 1, false, []byte("queued-until-up")))
}

func TestV5_PublishFailsWhenConnectionStaysDown(t *testing.T) {
	c := New(Options{
		Server: &url.URL{Scheme: "tcp", Host: "127.0.0.1:1"}, ClientID: t.Name(),
		AutoReconnect: true, ConnectRetry: true, ConnectRetryInterval: time.Hour,
		AckTimeout: 50 * time.Millisecond,
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	_, err := c.startManager()
	require.NoError(t, err)
	require.ErrorIs(t, c.Publish(context.Background(), "v5/one", 1, false, []byte("never-sent")), context.DeadlineExceeded)
}

func TestV5_ReconnectResubscribesAndFiresHooks(t *testing.T) {
	broker := brokerOrSkip(t)

	lost := make(chan error, 4)
	reconnecting := make(chan struct{}, 4)
	connected := make(chan struct{}, 4)

	// CleanStart drops the session, so the broker reports no session and the client must resubscribe
	c := New(Options{
		Server: broker, ClientID: t.Name(), AutoReconnect: true, CleanStart: true,
		KeepAlive: 30 * time.Second, AckTimeout: 10 * time.Second, ConnectTimeout: 5 * time.Second,
		OnConnect:        func() { connected <- struct{}{} },
		OnConnectionLost: func(err error) { lost <- err },
		OnReconnecting:   func() { reconnecting <- struct{}{} },
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	ctx := context.Background()
	require.NoError(t, c.Connect(ctx))
	recv(t, connected, "OnConnect after the first connection")

	got := make(chan transport.Delivery, 1)
	require.NoError(t, c.Subscribe(ctx, "v5/reconnect", 1, func(m transport.Delivery) { got <- m }))

	c.manager.cm.TerminateConnectionForTest()

	recv(t, lost, "OnConnectionLost after the connection drops")
	recv(t, reconnecting, "OnReconnecting after the connection drops")
	recv(t, connected, "OnConnect after the reconnect")

	require.Eventually(t, c.IsConnected, 10*time.Second, 50*time.Millisecond)

	// the subscription survives only if resubscribe ran on the new connection
	require.NoError(t, c.Publish(ctx, "v5/reconnect", 1, false, []byte("after-reconnect")))

	select {
	case m := <-got:
		assert.Equal(t, []byte("after-reconnect"), m.Payload)
	case <-time.After(5 * time.Second):
		t.Fatal("message not received after the reconnect, the resubscribe did not happen")
	}
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()

	select {
	case result := <-ch:
		return result
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)

		var zero T

		return zero
	}
}

func TestV5_ConnectIsNotReentrant(t *testing.T) {
	c := New(Options{
		Server: &url.URL{Scheme: "tcp", Host: "127.0.0.1:1"}, ConnectRetry: true,
		ConnectRetryInterval: time.Hour, ConnectTimeout: 50 * time.Millisecond,
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	ctx := context.Background()

	assert.ErrorIs(t, c.Connect(ctx), transport.ErrConnectTimeout)
	first := c.manager
	assert.ErrorIs(t, c.Connect(ctx), transport.ErrConnectTimeout)
	assert.Same(t, first, c.manager, "a second manager would fight the first over the client ID")

	c.Disconnect(time.Second)
	assert.ErrorIs(t, c.Connect(ctx), transport.ErrConnectTimeout)
	assert.NotSame(t, first, c.manager, "Connect after Disconnect starts a new manager")
}

func TestV5_DoesNotReconnectWhenDisabled(t *testing.T) {
	lost := make(chan error, 1)
	c := New(Options{
		Server: brokerOrSkip(t), ClientID: t.Name(), CleanStart: true, ConnectTimeout: 5 * time.Second,
		ConnectRetry: true, OnConnectionLost: func(err error) { lost <- err },
	})
	t.Cleanup(func() { c.Disconnect(time.Second) })
	require.NoError(t, c.Connect(context.Background()))
	m := c.manager
	m.cm.TerminateConnectionForTest()

	require.Error(t, recv(t, lost, "OnConnectionLost without AutoReconnect"))
	recv(t, m.cm.Done(), "manager shutdown without AutoReconnect")
	assert.False(t, c.IsConnected())
	assert.EqualValues(t, 1, c.connection, "initial retries must not enable reconnect")
}

func TestTopicMatches(t *testing.T) {
	for _, tc := range []struct {
		filter, topic string
		want          bool
	}{
		{"a/b", "a/b", true},
		{"a/b", "a/c", false},
		{"a/+", "a/b", true},
		{"a/+", "a/b/c", false},
		{"a/+/c", "a/b/c", true},
		{"a/#", "a/b/c", true},
		{"a/#", "a", true},
		{"a/+", "a/", true},
		{"a/+", "a", false},
		{"#", "a/b", true},
		{"#", "$SYS/broker", false},
		{"+/broker", "$SYS/broker", false},
		{"$SYS/#", "$SYS/broker", true},
		{"a/b", "a/b/c", false},
		{"a/b/c", "a/b", false},
		{"$share/group/a/b", "a/b", true},
		{"$share/group/a/#", "a/b/c", true},
		{"$share/group/a/b", "a/c", false},
		{"$share/group/#", "$SYS/broker", false},
		{"$share/group/$SYS/#", "$SYS/broker", true},
	} {
		assert.Equal(t, tc.want, topicMatches(tc.filter, tc.topic), "%q vs %q", tc.filter, tc.topic)
	}
}

func TestV5_HandlerCanSubscribe(t *testing.T) {
	client := New(Options{})
	ctx := context.Background()

	done := make(chan error, 1)

	require.NoError(t, client.Subscribe(ctx, "a/b", 1, func(transport.Delivery) {
		done <- client.Subscribe(ctx, "reply/1", 1, func(transport.Delivery) {})
	}))

	go func() { _, _ = client.route(nil, paho.PublishReceived{Packet: &paho.Publish{Topic: "a/b"}}) }()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a handler that subscribes deadlocked")
	}
}

func TestV5_UnmatchedMessageIsLogged(t *testing.T) {
	client := New(Options{})

	p := &capturePrinter{}
	client.errs = p

	handled, err := client.route(nil, paho.PublishReceived{Packet: &paho.Publish{Topic: "nobody/listening"}})

	assert.NoError(t, err)
	assert.False(t, handled)
	require.Len(t, p.lines, 1)
	assert.Contains(t, p.lines[0], "nobody/listening")
}

func TestV5_ResumedSessionDeliversQueuedMessage(t *testing.T) {
	broker := brokerOrSkip(t)
	clientID := fmt.Sprintf("%s-%d", t.Name(), time.Now().UnixNano())
	topic := "v5/resume/" + clientID
	newTopic := topic + "/new"
	sessionOpts := Options{
		Server: broker, ClientID: clientID, SessionExpiryInterval: 2 * time.Minute,
		KeepAlive: 30 * time.Second, ConnectTimeout: 5 * time.Second,
	}
	ctx := context.Background()
	pub := newTestClient(t, broker, true)
	require.NoError(t, pub.Publish(ctx, topic, 1, true, []byte("retained")))
	t.Cleanup(func() { require.NoError(t, pub.Publish(ctx, topic, 1, true, nil)) })

	// Client A subscribes, then disconnects without unsubscribing.
	a := New(sessionOpts)
	t.Cleanup(func() { a.Disconnect(time.Second) })
	require.NoError(t, a.Connect(ctx))
	retained := make(chan transport.Delivery, 1)
	require.NoError(t, a.Subscribe(ctx, topic, 1, func(m transport.Delivery) { retained <- m }))
	recv(t, retained, "the initial retained message")
	a.Disconnect(time.Second)

	require.NoError(t, pub.Publish(ctx, topic, 1, false, []byte("queued-while-offline")))

	connected := make(chan struct{}, 1)
	sessionOpts.OnConnect = func() { connected <- struct{}{} }
	b := New(sessionOpts)
	t.Cleanup(func() { b.Disconnect(time.Second) })

	got := make(chan transport.Delivery, 3)
	require.NoError(t, b.SubscribeMultiple(ctx, map[string]byte{topic: 1, newTopic: 1},
		func(m transport.Delivery) { got <- m }))

	require.NoError(t, b.Connect(ctx))
	recv(t, connected, "session restore")

	assert.Equal(t, []byte("queued-while-offline"), recv(t, got, "queued delivery").Payload)
	require.NoError(t, pub.Publish(ctx, newTopic, 1, false, []byte("new-filter")))
	assert.Equal(t, []byte("new-filter"), recv(t, got, "delivery for the new filter").Payload)
}

// manualAckPipe connects a paho client over an in-memory pipe, so a test can send PUBLISH packets
// and observe the PUBACKs the client returns.
type manualAckPipe struct {
	cli     *paho.Client
	pubacks chan uint16
	closed  chan struct{}
	server  net.Conn
}

func newManualAckPipe(t *testing.T, c *Client, publishes ...*packets.Publish) *manualAckPipe {
	t.Helper()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })
	t.Cleanup(func() { _ = serverConn.Close() })

	p := &manualAckPipe{
		pubacks: make(chan uint16, 4),
		closed:  make(chan struct{}),
		server:  serverConn,
	}

	p.cli = paho.NewClient(paho.ClientConfig{
		Conn:                       clientConn,
		EnableManualAcknowledgment: true,
		SendAcksInterval:           10 * time.Millisecond,
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){
			func(pr paho.PublishReceived) (bool, error) { return c.route(nil, pr) },
		},
	})

	go func() {
		defer close(p.closed)

		pkt, err := packets.ReadPacket(serverConn)
		if err != nil || pkt.Type != packets.CONNECT {
			return
		}

		_, _ = (&packets.Connack{Properties: &packets.Properties{}}).WriteTo(serverConn)

		for _, pub := range publishes {
			_, _ = pub.WriteTo(serverConn)
		}

		for {
			pkt, err := packets.ReadPacket(serverConn)
			if err != nil {
				return
			}

			if pkt.Type == packets.PUBACK {
				p.pubacks <- pkt.Content.(*packets.Puback).PacketID
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, err := p.cli.Connect(ctx, &paho.Connect{ClientID: t.Name(), KeepAlive: 60})
	require.NoError(t, err)

	return p
}

func (p *manualAckPipe) close() {
	_ = p.cli.Disconnect(&paho.Disconnect{ReasonCode: 0})
	<-p.cli.Done()
	_ = p.server.Close()
	<-p.closed
}

func TestV5_ManualAck(t *testing.T) {
	c := New(Options{AutoAckDisabled: true})
	assert.True(t, c.config(&connectionManager{}).EnableManualAcknowledgment)
	assert.False(t, New(Options{}).config(&connectionManager{}).EnableManualAcknowledgment)

	// without a live connection Ack must not panic
	require.NoError(t, c.Subscribe(context.Background(), "t", 1, func(d transport.Delivery) { d.Ack() }))
	handled, err := c.route(nil, paho.PublishReceived{Packet: &paho.Publish{Topic: "t", QoS: 1}})
	assert.NoError(t, err)
	assert.True(t, handled)
}

func TestV5_ManualAckEdgeCases(t *testing.T) {
	t.Run("auto-ack enabled leaves Delivery.Ack unset", func(t *testing.T) {
		c := New(Options{})
		p := &capturePrinter{}
		c.errs = p

		var got transport.Delivery

		require.NoError(t, c.Subscribe(context.Background(), "t", 1, func(d transport.Delivery) { got = d }))

		handled, err := c.route(nil, paho.PublishReceived{
			Client: paho.NewClient(paho.ClientConfig{}),
			Packet: &paho.Publish{Topic: "t", QoS: 1, PacketID: 1},
		})
		require.NoError(t, err)
		assert.True(t, handled)
		assert.Nil(t, got.Ack)
		assert.Empty(t, p.snapshot())
	})

	t.Run("QoS 0 has no acknowledgement", func(t *testing.T) {
		c := New(Options{AutoAckDisabled: true})

		var got transport.Delivery

		require.NoError(t, c.Subscribe(context.Background(), "t", 0, func(d transport.Delivery) { got = d }))

		_, err := c.route(nil, paho.PublishReceived{Packet: &paho.Publish{Topic: "t"}})
		require.NoError(t, err)
		assert.Nil(t, got.Ack)
	})

	t.Run("unmatched QoS 1 message does not stall subsequent manual acks and double Ack is idempotent", func(t *testing.T) {
		c := New(Options{AutoAckDisabled: true})
		errLogs := &capturePrinter{}
		c.errs = errLogs

		received := make(chan transport.Delivery, 2)
		require.NoError(t, c.Subscribe(context.Background(), "handled/topic", 1,
			func(d transport.Delivery) { received <- d }))

		p := newManualAckPipe(t, c,
			&packets.Publish{Topic: "unmatched/topic", QoS: 1, PacketID: 1, Payload: []byte("drop")},
			&packets.Publish{Topic: "handled/topic", QoS: 1, PacketID: 2, Payload: []byte("ok")},
		)

		msg := recv(t, received, "the handled delivery")
		require.NotNil(t, msg.Ack)

		// Calling Ack twice must be idempotent and not log any duplicate-ack error.
		msg.Ack()
		msg.Ack()

		gotIDs := make([]uint16, 0, 2)
		for len(gotIDs) < 2 {
			select {
			case id := <-p.pubacks:
				gotIDs = append(gotIDs, id)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for PUBACKs, got %v", gotIDs)
			}
		}

		assert.Equal(t, []uint16{1, 2}, gotIDs, "both unmatched and handled messages must be acknowledged in order")

		// A late Ack after the connection closed must be ignored without panicking or logging an error.
		p.close()
		c.ack(p.cli, &paho.Publish{Topic: "handled/topic", QoS: 1, PacketID: 2})

		// Only the dropped-message log should be present, no ack failure logs.
		logs := errLogs.snapshot()
		require.Len(t, logs, 1)
		assert.Contains(t, logs[0], "unmatched/topic")
	})

	t.Run("overlapping filters require all matched handlers to Ack before sending PUBACK", func(t *testing.T) {
		c := New(Options{AutoAckDisabled: true})
		errLogs := &capturePrinter{}
		c.errs = errLogs

		received := make(chan transport.Delivery, 2)
		handler := func(d transport.Delivery) { received <- d }

		require.NoError(t, c.Subscribe(context.Background(), "devices/+/status", 1, handler))
		require.NoError(t, c.Subscribe(context.Background(), "devices/#", 1, handler))

		p := newManualAckPipe(t, c, &packets.Publish{Topic: "devices/1/status", QoS: 1, PacketID: 7, Payload: []byte("up")})

		msg1 := recv(t, received, "the first handler delivery")
		msg2 := recv(t, received, "the second handler delivery")

		// Acking only the first handler (even twice) must not send PUBACK yet.
		msg1.Ack()
		msg1.Ack()

		select {
		case id := <-p.pubacks:
			t.Fatalf("unexpected early PUBACK for packet %d before second handler acked", id)
		case <-time.After(100 * time.Millisecond):
		}

		// Once the second handler also acks, PUBACK must be sent once.
		msg2.Ack()
		msg2.Ack()

		assert.Equal(t, uint16(7), recv(t, p.pubacks, "PUBACK after both handlers acked"))

		p.close()
		assert.Empty(t, errLogs.snapshot())
	})
}
