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
)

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

func receiveTopic(t *testing.T, ch <-chan string) string {
	t.Helper()

	select {
	case topic := <-ch:
		return topic
	case <-time.After(5 * time.Second):
		t.Fatal("waiting for a subscription delivery")

		return ""
	}
}

// localV5Broker accepts one connection, handles CONNECT, and hands the socket to the test.
func localV5Broker(t *testing.T, serve func(net.Conn) error) TCPAddress {
	t.Helper()

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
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

		packet, err := packets.ReadPacket(conn)
		if err != nil || packet.Type != packets.CONNECT {
			done <- fmt.Errorf("expected MQTT CONNECT: %v", err)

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
