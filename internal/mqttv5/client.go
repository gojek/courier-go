// Package mqttv5 holds the MQTT v5 client used by courier when MQTTv5 is selected.
//
// Client implements the gojek/paho.mqtt.golang Client interface on top of eclipse/paho.golang,
// so the pool, resolver, telemetry and middleware code in courier works unchanged for both protocol versions.
package mqttv5

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	"github.com/eclipse/paho.golang/paho/log"

	mqtt "github.com/gojek/paho.mqtt.golang"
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

// ErrNotStarted is returned when an operation is attempted before Connect.
var ErrNotStarted = errors.New("courier: mqtt v5 client not connected")

// nowFunc is swapped in tests.
var nowFunc = time.Now

type subscription struct {
	qos              byte
	cb               mqtt.MessageHandler
	confirmedSession uint64
	// from AddRoute, which registers a handler without subscribing
	noSub bool
}

// Client is an MQTT v5 implementation of mqtt.Client.
type Client struct {
	// never connected, only serves OptionsReader() so client metadata keeps working.
	mqtt.Client

	opts *mqtt.ClientOptions
	v5   Options
	errs log.Logger

	bmu         sync.Mutex
	lastAttempt time.Time
	lastDelay   time.Duration

	subOps chan struct{} // Serialises broker subscription changes and replay, not message delivery.

	mu           sync.Mutex
	cm           *autopaho.ConnectionManager
	cancel       context.CancelFunc
	connectToken *token
	subs         map[string]subscription
	connection   uint64 // Increments on each successful connection.
	session      uint64 // Increments only when the broker starts a new session.

	up           atomic.Bool
	closed       bool // Protected by mu.
	reconnecting atomic.Bool
}

// Options are the settings that exist only in MQTT v5.
type Options struct {
	// CleanStart clears any existing session on the first connection.
	CleanStart bool
	// SessionExpiryInterval is how long the broker keeps the session after disconnect, 0 ends it on disconnect.
	SessionExpiryInterval time.Duration
}

// New creates an MQTT v5 client from v3 style options plus the v5 only Options.
// KeepAlive, ConnectTimeout and ConnectRetry(Interval) are read from opts, CleanSession is not used.
func New(opts *mqtt.ClientOptions, v5 Options) *Client {
	return &Client{
		Client: mqtt.NewClient(opts),
		opts:   opts,
		v5:     v5,
		errs:   log.NOOPLogger{},
		subOps: make(chan struct{}, 1),
		subs:   map[string]subscription{},
	}
}

// IsConnected reports whether the connection to the broker is up.
func (v *Client) IsConnected() bool { return v.up.Load() }

// IsConnectionOpen reports whether the connection to the broker is up.
func (v *Client) IsConnectionOpen() bool { return v.up.Load() }

// Connect starts connecting, the token completes on first CONNACK.
// Calling it again while a connection manager is running joins that attempt.
func (v *Client) Connect() mqtt.Token {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.cm != nil {
		select {
		case <-v.cm.Done():
			// A failed or stopped manager no longer owns the client ID.
		default:
			if v.closed {
				return completed(ErrNotStarted)
			}

			return v.connectToken
		}
	}

	t := newToken()
	v.closed = false
	v.reconnecting.Store(false)

	ctx, cancel := context.WithCancel(context.Background())

	cm, err := autopaho.NewConnection(ctx, v.config(t, cancel))
	if err != nil {
		cancel()
		t.complete(err)

		return t
	}

	v.cm, v.cancel, v.connectToken = cm, cancel, t

	return t
}

func (v *Client) config(connectToken *token, cancel context.CancelFunc) autopaho.ClientConfig {
	o := v.opts

	cfg := autopaho.ClientConfig{
		Debug:                         log.NOOPLogger{},
		Errors:                        log.NOOPLogger{},
		PahoDebug:                     log.NOOPLogger{},
		PahoErrors:                    log.NOOPLogger{},
		ServerUrls:                    o.Servers,
		TlsCfg:                        o.TLSConfig,
		KeepAlive:                     uint16(o.KeepAlive),
		CleanStartOnInitialConnection: v.v5.CleanStart,
		ConnectTimeout:                o.ConnectTimeout,
		ReconnectBackoff:              v.reconnectBackoff,
		ConnectPacketBuilder:          v.credentials,
		OnConnectionUp:                v.connectionUp,
		OnConnectError: func(err error) {
			if v.reconnecting.Load() {
				// v3 calls OnReconnecting before every retry, autopaho only reports after each failed attempt.
				if o.AutoReconnect && o.OnReconnecting != nil {
					go o.OnReconnecting(v, o)
				}

				return
			}

			if !o.ConnectRetry {
				connectToken.complete(err)
				cancel()
			}
		},
		ClientConfig: paho.ClientConfig{
			ClientID:          o.ClientID,
			PacketTimeout:     o.AckTimeout,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){v.route},
			OnClientError:     func(err error) { v.connectionLost(connectToken, err, cancel) },
			OnServerDisconnect: func(d *paho.Disconnect) {
				err := fmt.Errorf("courier: server disconnected, reason code 0x%x", d.ReasonCode)
				v.connectionLost(connectToken, err, cancel)
			},
		},
	}

	secs := v.v5.SessionExpiryInterval / time.Second
	cfg.SessionExpiryInterval = uint32(min(max(secs, 0), math.MaxUint32))

	return cfg
}

func (v *Client) connectionUp(cm *autopaho.ConnectionManager, ack *paho.Connack) {
	v.mu.Lock()
	if v.closed || v.cm != cm {
		v.mu.Unlock()

		return
	}

	v.up.Store(true)
	v.reconnecting.Store(false)

	v.connection++

	if v.session == 0 || !ack.SessionPresent {
		v.session++
	}

	connection := v.connection
	v.connectToken.complete(nil)
	v.mu.Unlock()

	go func() {
		v.resubscribe(cm, connection, ack.SessionPresent)

		v.mu.Lock()
		current := v.connection == connection && v.up.Load()
		v.mu.Unlock()

		if current && v.opts.OnConnect != nil {
			v.opts.OnConnect(v)
		}
	}()
}

// reconnectBackoff is the delay before a connection attempt. The v3 client treats the two cases
// differently: a fixed ConnectRetryInterval until it first connects, and a doubling delay after a loss.
func (v *Client) reconnectBackoff(attempt int) time.Duration {
	if v.reconnecting.Load() {
		return v.lossBackoff()
	}

	if attempt == 0 {
		return 0
	}

	if d := v.opts.ConnectRetryInterval; d > 0 {
		return d
	}

	return defaultConnectRetryInterval
}

// lossBackoff mirrors the v3 backoff controller: a connection that stayed up starts over with no
// delay, otherwise the delay starts at 1s and doubles up to MaxReconnectInterval.
// autopaho resets its own attempt counter on every CONNACK, so the count has to be kept here.
func (v *Client) lossBackoff() time.Duration {
	maxDelay := v.opts.MaxReconnectInterval
	if maxDelay <= 0 {
		maxDelay = defaultMaxReconnectInterval
	}

	v.bmu.Lock()
	defer v.bmu.Unlock()

	now := nowFunc()
	if now.Sub(v.lastAttempt) > 2*stableConnection+v.lastDelay {
		v.lastAttempt, v.lastDelay = now, 0

		return 0
	}

	v.lastAttempt = now

	switch {
	case v.lastDelay <= 0:
		v.lastDelay = time.Second
	case v.lastDelay*2 >= maxDelay:
		v.lastDelay = maxDelay
	default:
		v.lastDelay *= 2
	}

	return v.lastDelay
}

// credentials is called for every connection attempt so refreshed credentials are picked up.
func (v *Client) credentials(c *paho.Connect, _ *url.URL) (*paho.Connect, error) {
	username, password := v.opts.Username, v.opts.Password
	if v.opts.CredentialsProvider != nil {
		username, password = v.opts.CredentialsProvider()
	}

	if username != "" {
		c.UsernameFlag, c.Username = true, username
	}

	if password != "" {
		c.PasswordFlag, c.Password = true, []byte(password)
	}

	return c, nil
}

// connectionLost can be called several times for one drop, only the first after a successful connect is acted on.
func (v *Client) connectionLost(t *token, err error, cancel context.CancelFunc) {
	v.mu.Lock()
	if v.connectToken != t || v.closed || !v.up.Swap(false) {
		v.mu.Unlock()

		return
	}

	v.reconnecting.Store(true)
	v.mu.Unlock()

	if !v.opts.AutoReconnect {
		cancel() // autopaho always reconnects unless cancelled
	}

	go func() {
		if v.opts.OnConnectionLost != nil {
			v.opts.OnConnectionLost(v, err)
		}

		if v.opts.AutoReconnect && v.opts.OnReconnecting != nil {
			v.opts.OnReconnecting(v, v.opts)
		}
	}()
}

// logResubscribeFailures reports a resubscribe the broker refused, naming each topic it refused.
func logResubscribeFailures(errs log.Logger, subs []paho.SubscribeOptions, resp *paho.Suback, err error) {
	if err != nil {
		errs.Printf("courier: resubscribing to %d topic(s) failed, they receive nothing: %v", len(subs), err)

		return
	}

	if resp == nil {
		return
	}

	for i, r := range resp.Reasons {
		if r >= reasonFailure && i < len(subs) {
			errs.Printf("courier: resubscribing to %q rejected, reason code 0x%x, it receives nothing",
				subs[i].Topic, r)
		}
	}
}

// Disconnect ends the connection, quiesce is the time in milliseconds allowed for a clean shutdown.
func (v *Client) Disconnect(quiesce uint) {
	v.mu.Lock()
	v.closed = true
	v.up.Store(false)
	cm, cancel := v.cm, v.cancel

	if v.connectToken != nil {
		v.connectToken.complete(ErrNotStarted)
	}
	v.mu.Unlock()

	if cm == nil {
		return
	}

	ctx, stop := context.WithTimeout(context.Background(), time.Duration(quiesce)*time.Millisecond)
	defer stop()

	_ = cm.Disconnect(ctx)

	cancel()
}

// Publish publishes a message.
func (v *Client) Publish(topic string, qos byte, retained bool, payload interface{}) mqtt.Token {
	b, err := toBytes(payload)
	if err != nil {
		return completed(err)
	}

	p := &paho.Publish{Topic: topic, QoS: qos, Retain: retained, Payload: b}

	return v.run(context.Background(), func(ctx context.Context, cm *autopaho.ConnectionManager) error {
		resp, err := cm.Publish(ctx, p)

		// The v3 client stores a publish made while it is reconnecting and sends it on the new
		// connection, so wait for the reconnect here rather than failing straight away.
		if errors.Is(err, autopaho.ConnectionDownError) && v.opts.AutoReconnect {
			if awaitErr := cm.AwaitConnection(ctx); awaitErr != nil {
				return err
			}

			resp, err = cm.Publish(ctx, p)
		}

		if err != nil {
			return err
		}

		if resp != nil && resp.ReasonCode >= reasonFailure {
			return fmt.Errorf("courier: publish rejected, reason code 0x%x", resp.ReasonCode)
		}

		return nil
	})
}

// Subscribe subscribes to a single topic filter.
func (v *Client) Subscribe(topic string, qos byte, callback mqtt.MessageHandler) mqtt.Token {
	return v.SubscribeMultiple(map[string]byte{topic: qos}, callback)
}

// SubscribeMultiple subscribes to multiple topic filters. The route is registered
// immediately even if the client is not yet connected, so a handler added before Connect
// sees whatever a resumed session already had queued. Pending filters are sent once connected.
func (v *Client) SubscribeMultiple(filters map[string]byte, callback mqtt.MessageHandler) mqtt.Token {
	return v.subscribe(context.Background(), filters, callback)
}

// Unsubscribe removes the subscriptions for the topic filters.
func (v *Client) Unsubscribe(topics ...string) mqtt.Token {
	return v.unsubscribe(context.Background(), topics)
}

// AddRoute adds a handler for messages on a topic filter without subscribing.
func (v *Client) AddRoute(topic string, callback mqtt.MessageHandler) {
	v.subOps <- struct{}{}
	defer v.unlockSubscriptions()

	v.mu.Lock()
	v.subs[topic] = subscription{cb: callback, noSub: true}
	v.mu.Unlock()
}

// route delivers a received message to the handlers whose filter matches it.
// Copy the handlers first so they can change subscriptions without holding v.mu.
func (v *Client) route(pr paho.PublishReceived) (bool, error) {
	v.mu.Lock()

	var handlers []mqtt.MessageHandler

	for filter, s := range v.subs {
		if topicMatches(filter, pr.Packet.Topic) {
			handlers = append(handlers, s.cb)
		}
	}
	v.mu.Unlock()

	if len(handlers) == 0 {
		// paho acks it anyway, so the broker drops it, and withholding the ack would stall every
		// later one behind it in paho's in-order tracker.
		v.errs.Printf("courier: no handler for a message on %q, it was dropped", pr.Packet.Topic)

		return false, nil
	}

	for _, h := range handlers {
		h(v, &message{p: pr.Packet})
	}

	return true, nil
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

// run calls f and returns an already completed token. The v5 library blocks until the broker
// answers, unlike the v3 one, so there is nothing to wait for afterwards. The call ends when
// the caller's ctx ends or opTimeout passes, whichever comes first.
func (v *Client) run(ctx context.Context, f func(context.Context, *autopaho.ConnectionManager) error) mqtt.Token {
	v.mu.Lock()
	cm := v.cm
	v.mu.Unlock()

	if cm == nil {
		return completed(ErrNotStarted)
	}

	ctx, cancel := context.WithTimeout(ctx, v.opTimeout())
	defer cancel()

	return completed(f(ctx, cm))
}

func (v *Client) opTimeout() time.Duration {
	if v.opts.AckTimeout > 0 {
		return v.opts.AckTimeout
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

func toBytes(payload interface{}) ([]byte, error) {
	switch p := payload.(type) {
	case []byte:
		return p, nil
	case string:
		return []byte(p), nil
	case nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("courier: unsupported payload type %T", payload)
	}
}

// message adapts a received PUBLISH to mqtt.Message.
type message struct {
	p *paho.Publish
}

func (m *message) Duplicate() bool   { return m.p.Duplicate() }
func (m *message) Qos() byte         { return m.p.QoS }
func (m *message) Retained() bool    { return m.p.Retain }
func (m *message) Topic() string     { return m.p.Topic }
func (m *message) MessageID() uint16 { return m.p.PacketID }
func (m *message) Payload() []byte   { return m.p.Payload }
func (m *message) Ack()              {}

type token struct {
	once sync.Once
	done chan struct{}
	err  error
}

func newToken() *token { return &token{done: make(chan struct{})} }

// completed returns a token that already holds the result of a finished call.
func completed(err error) *token {
	t := newToken()
	t.complete(err)

	return t
}

func (t *token) complete(err error) {
	t.once.Do(func() {
		t.err = err
		close(t.done)
	})
}

func (t *token) Wait() bool {
	<-t.done

	return true
}

func (t *token) WaitTimeout(d time.Duration) bool {
	select {
	case <-t.done:
		return true
	case <-time.After(d):
		return false
	}
}

func (t *token) Done() <-chan struct{} { return t.done }

func (t *token) finished() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (t *token) Error() error {
	select {
	case <-t.done:
		return t.err
	default:
		return nil
	}
}
