// Package mqttv5 implements Courier's MQTT v5 transport on top of Eclipse Paho.
package mqttv5

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/eclipse/paho.golang/paho/log"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

const (
	defaultOpTimeout = 30 * time.Second
	// defaultMaxReconnectInterval matches the v3 client's default.
	defaultMaxReconnectInterval = 10 * time.Minute
	// MQTT v5 reason codes at or above this value are failures.
	reasonFailure = 0x80
	// defaultConnectRetryInterval matches the v3 client's default.
	defaultConnectRetryInterval = 30 * time.Second
	// stableConnection is how long a connection must hold for the next loss to count as a fresh one.
	stableConnection = 3 * time.Second
)

// ErrNotStarted is returned when an operation needs a connection manager and none is running.
var ErrNotStarted = errors.New("courier: mqtt v5 client not connected")

// nowFunc is swapped in tests.
var nowFunc = time.Now

type subscription struct {
	qos              byte
	cb               transport.MessageHandler
	confirmedSession uint64
}

// Client implements Courier's MQTT v5 transport.
type Client struct {
	opts  Options
	debug log.Logger
	errs  log.Logger

	subOps chan struct{} // Serialises broker subscription changes and replay, not message delivery.

	mu         sync.Mutex
	manager    *connectionManager
	subs       map[string]subscription
	connection uint64 // Increments on each successful connection.
	session    uint64 // Increments only when the broker starts a new session.

	up     atomic.Bool
	closed bool // Protected by mu.
}

// Options configures an MQTT v5 connection.
type Options struct {
	Server               *url.URL
	ClientID             string
	Username             string
	Password             string
	CredentialsProvider  func() (string, string)
	TLSConfig            *tls.Config
	KeepAlive            time.Duration
	ConnectTimeout       time.Duration
	AckTimeout           time.Duration
	ConnectRetry         bool
	ConnectRetryInterval time.Duration
	AutoReconnect        bool
	MaxReconnectInterval time.Duration

	// CleanStart clears any existing session on the first connection.
	CleanStart bool
	// SessionExpiryInterval is how long the broker keeps the session after disconnect, 0 ends it on disconnect.
	SessionExpiryInterval time.Duration

	// AutoAckDisabled makes handlers acknowledge QoS 1 and 2 deliveries with Delivery.Ack.
	// Withholding an acknowledgement delays later acknowledgements on that connection.
	AutoAckDisabled bool

	// WriteTimeout bounds each socket write on the broker connection.
	// When zero, it defaults to min(5s, AckTimeout/2), or 5s without an AckTimeout.
	WriteTimeout time.Duration

	// LogLevel controls the Paho library logs, JSON on stdout. They are off by default.
	LogLevel LogLevel

	OnConnect        func()
	OnConnectionLost func(error)
	OnReconnecting   func()
}

// New creates an MQTT v5 client. It does not open a connection until Connect.
func New(opts Options) *Client {
	debug, errs := pahoLoggers(opts.LogLevel, opts.ClientID, os.Stdout)

	return &Client{
		opts:   opts,
		debug:  debug,
		errs:   errs,
		subOps: make(chan struct{}, 1),
		subs:   map[string]subscription{},
	}
}

// IsConnected reports whether the connection to the broker is up.
func (c *Client) IsConnected() bool { return c.up.Load() }

// logResubscribeFailures reports a resubscribe the broker refused, naming each topic it refused.
func logResubscribeFailures(errs log.Logger, subs []paho.SubscribeOptions, resp *paho.Suback, err error) {
	if resp == nil || len(resp.Reasons) != len(subs) {
		if err != nil {
			errs.Printf("courier: could not confirm resubscription to %d filter(s): %v", len(subs), err)
		} else if resp != nil {
			errs.Printf("courier: resubscribe returned %d reason codes for %d filters", len(resp.Reasons), len(subs))
		}

		return
	}

	for i, r := range resp.Reasons {
		if r >= reasonFailure {
			errs.Printf("courier: resubscribing to %q rejected, reason code 0x%x", subs[i].Topic, r)
		}
	}
}

// Publish publishes a message without MQTT v5 properties.
func (c *Client) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	return c.PublishWithProperties(ctx, topic, qos, retained, payload, nil)
}

// PublishWithProperties publishes a message with the given MQTT v5 properties.
// Cancelling ctx stops waiting for the connection or an acknowledgement. It does not recall a packet
// already sent or interrupt a socket write in progress.
func (c *Client) PublishWithProperties(
	ctx context.Context, topic string, qos byte, retained bool, payload []byte, props *transport.Properties,
) error {
	properties, err := packetProperties(props)
	if err != nil {
		return err
	}

	cm, err := c.getConnectionManager(ctx)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.opTimeout())
	defer cancel()

	p := &paho.Publish{Topic: topic, QoS: qos, Retain: retained, Payload: payload, Properties: properties}
	resp, err := cm.Publish(ctx, p)

	// Only wait and retry when Paho did not send the packet because the connection was down.
	if errors.Is(err, autopaho.ConnectionDownError) && c.opts.AutoReconnect {
		if awaitErr := cm.AwaitConnection(ctx); awaitErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return err
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		resp, err = cm.Publish(ctx, p)
	}

	if err != nil {
		return err
	}

	// Paho returns errors for rejected PUBACK/PUBREC packets, but treats a final
	// PUBCOMP 0x92 as completion so a QoS 2 flow can recover from a session mismatch.
	if resp != nil && resp.ReasonCode >= reasonFailure &&
		(qos != 2 || resp.ReasonCode != packets.PubcompPacketIdentifierNotFound) {
		return fmt.Errorf("courier: publish rejected, reason code 0x%x", resp.ReasonCode)
	}

	return nil
}

// route delivers a received message to the handlers whose filter matches it.
// Copy the handlers first so they can change subscriptions without holding c.mu.
func (c *Client) route(m *connectionManager, pr paho.PublishReceived) (bool, error) {
	c.mu.Lock()
	if c.manager != m || c.closed {
		c.mu.Unlock()

		return false, nil
	}

	var handlers []transport.MessageHandler

	for filter, s := range c.subs {
		if topicMatches(filter, pr.Packet.Topic) {
			handlers = append(handlers, s.cb)
		}
	}
	c.mu.Unlock()

	manual := c.opts.AutoAckDisabled && pr.Packet.QoS > 0

	if len(handlers) == 0 {
		c.errs.Printf("courier: no handler for a message on %q, it was dropped", pr.Packet.Topic)

		// With manual acknowledgement paho adds the packet to its in-order tracker before invoking handlers.
		// Ack it here so a dropped message cannot stall every later ack behind it. Otherwise paho acks it anyway.
		if manual {
			c.ack(pr.Client, pr.Packet)
		}

		return false, nil
	}

	delivery := transport.Delivery{
		Topic:      pr.Packet.Topic,
		Payload:    pr.Packet.Payload,
		PacketID:   pr.Packet.PacketID,
		QoS:        pr.Packet.QoS,
		Duplicate:  pr.Packet.Duplicate(),
		Retained:   pr.Packet.Retain,
		Properties: deliveryProperties(pr.Packet.Properties),
	}

	var remaining *atomic.Int32
	if manual {
		remaining = &atomic.Int32{}
		remaining.Store(int32(len(handlers)))
	}

	for _, h := range handlers {
		d := delivery

		if remaining != nil {
			var once sync.Once

			d.Ack = func() {
				once.Do(func() {
					if remaining.Add(-1) == 0 {
						c.ack(pr.Client, pr.Packet)
					}
				})
			}
		}

		h(d)
	}

	return true, nil
}

// ack acknowledges a message on the connection that received it, in receipt order.
// Late calls after that connection has closed are ignored so they cannot affect a later connection.
func (c *Client) ack(cli *paho.Client, p *paho.Publish) {
	if cli == nil {
		return
	}

	select {
	case <-cli.Done():
		return
	default:
	}

	if err := cli.Ack(p); err != nil {
		c.errs.Printf("courier: acknowledging message on %q failed: %v", p.Topic, err)
	}
}

// topicMatches reports whether an MQTT topic filter matches a topic name.
func topicMatches(filter, topic string) bool {
	if share, ok := strings.CutPrefix(filter, "$share/"); ok {
		_, filter, _ = strings.Cut(share, "/")
	}

	if strings.HasPrefix(topic, "$") && !strings.HasPrefix(filter, "$") {
		return false // A leading wildcard does not match MQTT system topics.
	}

	for {
		part, rest, more := strings.Cut(filter, "/")
		level, tail, hasTail := strings.Cut(topic, "/")

		if part == "#" {
			return !more
		}

		if part != "+" && part != level {
			return false
		}

		if !more || !hasTail {
			return more == hasTail || (more && rest == "#")
		}

		filter, topic = rest, tail
	}
}

func (c *Client) getConnectionManager(ctx context.Context) (*autopaho.ConnectionManager, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || c.manager == nil || c.manager.ctx.Err() != nil {
		return nil, ErrNotStarted
	}

	return c.manager.cm, nil
}

func (c *Client) opTimeout() time.Duration {
	if c.opts.AckTimeout > 0 {
		return c.opts.AckTimeout
	}

	return defaultOpTimeout
}

func firstFailure(op string, reasons []byte) error {
	for _, r := range reasons {
		if r >= reasonFailure {
			return fmt.Errorf("courier: %s rejected, reason code 0x%x", op, r)
		}
	}

	return nil
}
