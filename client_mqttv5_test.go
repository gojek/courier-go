package courier

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/stretchr/testify/require"

	"github.com/gojek/courier-go/internal/mqtt/v5"
)

func TestMQTTv5StartupRecovery(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("initial_retry_%t", retry), func(t *testing.T) {
			// Reserve a port so the client can start with the endpoint down and retry the same address.
			unavailable := listenV5(t, 0)
			port := unavailable.Addr().(*net.TCPAddr).Port
			require.NoError(t, unavailable.Close())

			connected := make(chan struct{}, 1)
			opts := []ClientOption{
				WithAddress("127.0.0.1", uint16(port)), WithMQTTVersion(MQTTv5),
				WithConnectTimeout(200 * time.Millisecond),
				WithOnConnect(func(PubSub) { connected <- struct{}{} }),
			}
			if retry {
				opts = append(opts, ConnectRetryInterval(20*time.Millisecond))
			}

			c, err := NewClient(opts...)
			require.NoError(t, err)
			defer c.Stop()

			err = c.Start()
			if retry {
				require.ErrorIs(t, err, ErrConnectTimeout)
			} else {
				var dialErr *net.OpError
				require.ErrorAs(t, err, &dialErr)
			}
			require.False(t, c.IsConnected())

			serveV5(t, listenV5(t, port), func(conn net.Conn) error {
				_, err := expectV5Packet(conn, packets.DISCONNECT)

				return err
			})

			if !retry {
				require.NoError(t, c.Start(), "the same client should start again after a failed attempt")
			}

			// With initial retry enabled the original manager connects without a second Start.
			receiveV5(t, connected)
			require.True(t, c.IsConnected())
		})
	}
}

func TestMQTTv5StopDuringStartup(t *testing.T) {
	ln := listenV5(t, 0)
	address := ln.Addr().(*net.TCPAddr)
	connectRead := make(chan error, 1)
	release := make(chan struct{})
	defer close(release)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			connectRead <- err

			return
		}
		defer func() { _ = conn.Close() }()

		_, err = expectV5Packet(conn, packets.CONNECT)
		connectRead <- err
		<-release // Hold the handshake open without sending CONNACK.
	}()

	c, err := NewClient(WithAddress(address.IP.String(), uint16(address.Port)), WithMQTTVersion(MQTTv5),
		WithConnectTimeout(30*time.Second), WithGracefulShutdownPeriod(time.Second))
	require.NoError(t, err)
	t.Cleanup(c.Stop)

	started := make(chan error, 1)
	go func() { started <- c.Start() }()
	require.NoError(t, receiveV5(t, connectRead))

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	receiveV5(t, stopped)
	require.ErrorIs(t, receiveV5(t, started), mqttv5.ErrNotStarted)
	require.False(t, c.IsConnected())
}

func TestMQTTv5OperationCancellation(t *testing.T) {
	const topic = "test/pending"
	handler := func(context.Context, PubSub, *Message) {}
	tests := []struct {
		name      string
		packet    byte
		timeout   error
		operation func(context.Context, *Client) error
	}{
		{"publish", packets.PUBLISH, ErrPublishTimeout, func(ctx context.Context, c *Client) error {
			return c.Publish(ctx, topic, "data", QOSOne)
		}},
		{"subscribe", packets.SUBSCRIBE, ErrSubscribeTimeout, func(ctx context.Context, c *Client) error {
			return c.Subscribe(ctx, topic, handler, QOSOne)
		}},
		{"subscribe_multiple", packets.SUBSCRIBE, ErrSubscribeMultipleTimeout, func(ctx context.Context, c *Client) error {
			return c.SubscribeMultiple(ctx, map[string]QOSLevel{topic: QOSOne, topic + "/2": QOSOne}, handler)
		}},
		{"unsubscribe", packets.UNSUBSCRIBE, ErrUnsubscribeTimeout, func(ctx context.Context, c *Client) error {
			return c.Unsubscribe(ctx, topic)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := make(chan struct{}, 1)
			addr := localV5Broker(t, func(conn net.Conn) error {
				if tt.packet == packets.UNSUBSCRIBE {
					sub, err := expectV5Packet(conn, packets.SUBSCRIBE)
					if err != nil {
						return err
					}

					p := sub.Content.(*packets.Subscribe)
					ack := &packets.Suback{PacketID: p.PacketID, Reasons: []byte{packets.SubackGrantedQoS1},
						Properties: &packets.Properties{}}
					if _, err := ack.WriteTo(conn); err != nil {
						return err
					}
				}

				if _, err := expectV5Packet(conn, tt.packet); err != nil {
					return err
				}
				request <- struct{}{}
				// Don't acknowledge the requests: the caller's deadline and the ACK timeout must both take effect.
				for range 2 {
					if _, err := expectV5Packet(conn, tt.packet); err != nil {
						return err
					}
				}

				_, err := expectV5Packet(conn, packets.DISCONNECT)

				return err
			})

			c, err := NewClient(WithAddress(addr.Host, addr.Port), WithMQTTVersion(MQTTv5), WithAckTimeout(time.Second))
			require.NoError(t, err)
			t.Cleanup(c.Stop)
			require.NoError(t, c.Start())

			if tt.packet == packets.UNSUBSCRIBE {
				require.NoError(t, c.Subscribe(context.Background(), topic, handler, QOSOne))
			}
			before := c.readSubscriptionMeta()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- tt.operation(ctx, c) }()
			receiveV5(t, request)
			cancel()
			require.ErrorIs(t, receiveV5(t, result), context.Canceled)
			require.Equal(t, before, c.readSubscriptionMeta())

			deadline, done := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer done()
			require.ErrorIs(t, tt.operation(deadline, c), context.DeadlineExceeded)
			require.ErrorIs(t, tt.operation(context.Background(), c), tt.timeout)
			require.Equal(t, before, c.readSubscriptionMeta())
		})
	}
}

func TestMQTTv5PartialSubscriptionAcks(t *testing.T) {
	const oldTopic, newTopic, rejectedTopic = "test/old", "test/new", "test/rejected"

	afterSubscribe := make(chan struct{})
	addr := localV5Broker(t, func(conn net.Conn) error {
		subscribeCount := 0

		for {
			packet, err := packets.ReadPacket(conn)
			if err != nil {
				return err
			}

			switch p := packet.Content.(type) {
			case *packets.Pingreq:
				if _, err := packets.NewControlPacket(packets.PINGRESP).WriteTo(conn); err != nil {
					return err
				}
			case *packets.Subscribe:
				subscribeCount++
				reasons := make([]byte, len(p.Subscriptions))
				for i, sub := range p.Subscriptions {
					reasons[i] = packets.SubackGrantedQoS1
					if subscribeCount == 2 && sub.Topic != newTopic {
						reasons[i] = packets.SubackNotauthorized
					}
				}

				ack := &packets.Suback{PacketID: p.PacketID, Reasons: reasons, Properties: &packets.Properties{}}
				if _, err := ack.WriteTo(conn); err != nil {
					return err
				}

				if subscribeCount == 2 {
					select {
					case <-afterSubscribe:
					case <-time.After(5 * time.Second):
						return errors.New("waiting for mixed subscription result")
					}

					for _, topic := range []string{oldTopic, newTopic} {
						if _, err := (&packets.Publish{Topic: topic}).WriteTo(conn); err != nil {
							return err
						}
					}
				}
			case *packets.Unsubscribe:
				reasons := make([]byte, len(p.Topics))
				for i, topic := range p.Topics {
					if topic == oldTopic {
						reasons[i] = packets.UnsubackNotAuthorized
					}
				}

				ack := &packets.Unsuback{PacketID: p.PacketID, Reasons: reasons, Properties: &packets.Properties{}}
				if _, err := ack.WriteTo(conn); err != nil {
					return err
				}

				if _, err := (&packets.Publish{Topic: oldTopic}).WriteTo(conn); err != nil {
					return err
				}
			case *packets.Disconnect:
				return nil
			default:
				return fmt.Errorf("unexpected packet type %d", packet.Type)
			}
		}
	})

	c, err := NewClient(WithAddress(addr.Host, addr.Port), WithMQTTVersion(MQTTv5), WithAckTimeout(2*time.Second))
	require.NoError(t, err)
	require.NoError(t, c.Start())
	t.Cleanup(c.Stop)

	ctx := context.Background()
	oldHandler, newHandler := make(chan string, 2), make(chan string, 2)
	require.NoError(t, c.Subscribe(ctx, oldTopic, func(_ context.Context, _ PubSub, m *Message) {
		oldHandler <- m.Topic
	}, QOSOne))
	require.Error(t, c.SubscribeMultiple(ctx, map[string]QOSLevel{
		oldTopic: QOSTwo, newTopic: QOSOne, rejectedTopic: QOSOne,
	}, func(_ context.Context, _ PubSub, m *Message) {
		newHandler <- m.Topic
	}))
	close(afterSubscribe)
	require.Equal(t, map[string]QOSLevel{oldTopic: QOSOne, newTopic: QOSOne}, c.readSubscriptionMeta())
	require.Equal(t, oldTopic, receiveTopic(t, oldHandler))
	require.Equal(t, newTopic, receiveTopic(t, newHandler))

	require.Error(t, c.Unsubscribe(ctx, newTopic, oldTopic))
	require.Equal(t, map[string]QOSLevel{oldTopic: QOSOne}, c.readSubscriptionMeta())
	require.Equal(t, oldTopic, receiveTopic(t, oldHandler))
}

func TestMQTTv5CancellationOnWire(t *testing.T) {
	sent := make(chan struct{})
	addr := localV5Broker(t, func(conn net.Conn) error {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return err
		}

		p, ok := packet.Content.(*packets.Publish)
		if !ok || p.Topic != "test/in-flight" || p.QoS != 1 {
			return fmt.Errorf("expected only the in-flight QoS 1 publish, got packet type %d", packet.Type)
		}
		close(sent)

		// Withhold PUBACK so the caller, rather than the broker, ends the wait.
		packet, err = packets.ReadPacket(conn)
		if err == nil && packet.Type != packets.DISCONNECT {
			return fmt.Errorf("unexpected packet type %d", packet.Type)
		}

		return err
	})

	c, err := NewClient(WithAddress(addr.Host, addr.Port), WithMQTTVersion(MQTTv5), KeepAlive(0))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler := func(context.Context, PubSub, *Message) {}
	require.ErrorIs(t, c.Subscribe(ctx, "test/cancelled", handler), context.Canceled)
	require.Empty(t, c.readSubscriptionMeta())
	require.NoError(t, c.Start())
	t.Cleanup(c.Stop)

	require.ErrorIs(t, c.Publish(ctx, "test/cancelled", "payload"), context.Canceled)
	require.ErrorIs(t, c.Subscribe(ctx, "test/cancelled", handler), context.Canceled)
	require.ErrorIs(t, c.Unsubscribe(ctx, "test/cancelled"), context.Canceled)

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- c.Publish(ctx, "test/in-flight", "payload", QOSOne) }()

	select {
	case <-sent:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for QoS 1 publish")
	}

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("publish did not return after cancellation")
	}
}

func TestMQTTv5ManualAckQoS2(t *testing.T) {
	const topic = "test/manual-qos2"
	const packetID = 7

	subscribed, completed := make(chan struct{}), make(chan struct{})
	addr := localV5Broker(t, func(conn net.Conn) error {
		p, err := readV5Packet(conn, packets.SUBSCRIBE)
		if err != nil {
			return err
		}

		sub := p.Content.(*packets.Subscribe)
		suback := &packets.Suback{PacketID: sub.PacketID, Reasons: []byte{packets.SubackGrantedQoS2}}
		if _, err := suback.WriteTo(conn); err != nil {
			return err
		}

		select {
		case <-subscribed:
		case <-time.After(5 * time.Second):
			return errors.New("waiting for QoS 2 subscription")
		}

		if _, err := (&packets.Publish{Topic: topic}).WriteTo(conn); err != nil {
			return err
		}

		if _, err := (&packets.Publish{Topic: topic, QoS: 2, PacketID: packetID}).WriteTo(conn); err != nil {
			return err
		}

		rec, err := readV5Packet(conn, packets.PUBREC)
		if err != nil {
			return err
		}
		if rec.PacketID() != packetID {
			return fmt.Errorf("PUBREC acknowledged packet %d", rec.PacketID())
		}

		if _, err := (&packets.Pubrel{PacketID: packetID}).WriteTo(conn); err != nil {
			return err
		}

		comp, err := readV5Packet(conn, packets.PUBCOMP)
		if err != nil {
			return err
		}
		if comp.PacketID() != packetID {
			return fmt.Errorf("PUBCOMP acknowledged packet %d", comp.PacketID())
		}
		close(completed)

		_, err = readV5Packet(conn, packets.DISCONNECT)

		return err
	})

	c, err := NewClient(WithAddress(addr.Host, addr.Port), WithMQTTVersion(MQTTv5), KeepAlive(0), WithAutoAckDisabled(true))
	require.NoError(t, err)
	require.NoError(t, c.Start())
	t.Cleanup(c.Stop)

	got := make(chan *Message, 2)
	require.NoError(t, c.Subscribe(context.Background(), topic, func(_ context.Context, _ PubSub, m *Message) {
		got <- m
	}, QOSTwo))
	close(subscribed)

	select {
	case m := <-got:
		require.Equal(t, QOSZero, m.QoS)
		require.Nil(t, m.ack)
		m.Ack()
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for QoS 0 delivery")
	}

	select {
	case m := <-got:
		require.Equal(t, QOSTwo, m.QoS)
		require.NotNil(t, m.ack)
		m.Ack()
		m.Ack()
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for QoS 2 delivery")
	}

	select {
	case <-completed:
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for PUBREC/PUBREL/PUBCOMP")
	}
}

func readV5Packet(conn net.Conn, want byte) (*packets.ControlPacket, error) {
	p, err := packets.ReadPacket(conn)
	if err != nil {
		return nil, err
	}
	if p.Type != want {
		return nil, fmt.Errorf("got MQTT packet type %d, want %d", p.Type, want)
	}

	return p, nil
}

func receiveTopic(t *testing.T, ch <-chan string) string {
	t.Helper()

	return receiveV5(t, ch)
}

func receiveV5[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the MQTT test event")

		var zero T

		return zero
	}
}

// localV5Broker accepts one connection, handles CONNECT, and hands the socket to the test.
func localV5Broker(t *testing.T, serve func(net.Conn) error) TCPAddress {
	t.Helper()

	return serveV5(t, listenV5(t, 0), serve)
}

func listenV5(t *testing.T, port int) *net.TCPListener {
	t.Helper()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	return ln
}

func serveV5(t *testing.T, ln *net.TCPListener, serve func(net.Conn) error) TCPAddress {
	t.Helper()

	done := make(chan error, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			done <- err

			return
		}
		defer func() { _ = conn.Close() }()

		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			done <- err

			return
		}

		if _, err := expectV5Packet(conn, packets.CONNECT); err != nil {
			done <- err

			return
		}

		if _, err := (&packets.Connack{Properties: &packets.Properties{}}).WriteTo(conn); err != nil {
			done <- err

			return
		}

		done <- serve(conn)
	}()

	t.Cleanup(func() {
		_ = ln.Close()

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("test broker did not stop")
		}
	})

	addr := ln.Addr().(*net.TCPAddr)

	return TCPAddress{Host: addr.IP.String(), Port: uint16(addr.Port)}
}

func expectV5Packet(conn net.Conn, packetType byte) (*packets.ControlPacket, error) {
	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return nil, err
		}

		switch packet.Type {
		case packetType:
			return packet, nil
		case packets.PINGREQ:
			if _, err := packets.NewControlPacket(packets.PINGRESP).WriteTo(conn); err != nil {
				return nil, err
			}

		default:
			return nil, fmt.Errorf("expected MQTT packet type %d, got %d", packetType, packet.Type)
		}
	}
}
