// Package mqttv4 implements Courier's MQTT 3.1.1 transport on top of Eclipse Paho.
package mqttv4

import (
	"context"
	"crypto/tls"
	"sync/atomic"
	"time"

	"github.com/gojek/courier-go/internal/mqtt/transport"
	mqtt "github.com/gojek/paho.mqtt.golang"
)

// NewClientFunc is the paho client constructor. Tests may replace it.
var NewClientFunc = defaultNewClientFunc()

// Options configures an MQTT v3.1.1 connection.
type Options struct {
	Broker                string
	ClientID              string
	Username              string
	Password              string
	CredentialsProvider   func() (string, string)
	ConnectRetry          bool
	ConnectRetryInterval  time.Duration
	ResumeSubs            bool
	TLSConfig             *tls.Config
	AutoReconnect         bool
	CleanSession          bool
	OrderMatters          bool
	KeepAlive             time.Duration
	ConnectTimeout        time.Duration
	MaxReconnectInterval  time.Duration
	WriteTimeout          time.Duration
	AckTimeout            time.Duration
	PahoLogLevel          mqtt.LogLevel
	PublishTimeout        error
	SubscribeTimeout      error
	SubscribeMultiTimeout error
	UnsubscribeTimeout    error
	OnConnect             func()
	OnConnectionLost      func(error)
	OnReconnecting        func(string)
}

// Client implements Courier's MQTT v3 transport.
type Client struct {
	client                mqtt.Client
	connectTimeout        time.Duration
	writeTimeout          time.Duration
	publishTimeout        error
	subscribeTimeout      error
	subscribeMultiTimeout error
	unsubscribeTimeout    error
}

// New creates an MQTT v3 client. It does not open a connection until Connect.
func New(opts Options) *Client {
	pOpts := mqtt.NewClientOptions().
		SetClientID(opts.ClientID).
		SetUsername(opts.Username).
		SetPassword(opts.Password).
		SetCredentialsProvider(opts.CredentialsProvider)

	if opts.ConnectRetry {
		pOpts.SetConnectRetry(true)
		pOpts.SetConnectRetryInterval(opts.ConnectRetryInterval)
	}

	pOpts.AddBroker(opts.Broker).
		SetResumeSubs(opts.ResumeSubs).
		SetTLSConfig(opts.TLSConfig).
		SetAutoReconnect(opts.AutoReconnect).
		SetCleanSession(opts.CleanSession).
		SetOrderMatters(opts.OrderMatters).
		SetKeepAlive(opts.KeepAlive).
		SetConnectTimeout(opts.ConnectTimeout).
		SetMaxReconnectInterval(opts.MaxReconnectInterval).
		SetReconnectingHandler(func(_ mqtt.Client, o *mqtt.ClientOptions) {
			if opts.OnReconnecting != nil {
				opts.OnReconnecting(o.ClientID)
			}
		}).
		SetConnectionLostHandler(func(_ mqtt.Client, err error) {
			if opts.OnConnectionLost != nil {
				opts.OnConnectionLost(err)
			}
		}).
		SetOnConnectHandler(func(mqtt.Client) {
			if opts.OnConnect != nil {
				opts.OnConnect()
			}
		}).
		SetWriteTimeout(opts.WriteTimeout).
		SetLogLevel(opts.PahoLogLevel).
		SetAckTimeout(opts.AckTimeout)

	publishTO := opts.PublishTimeout

	if publishTO == nil {
		publishTO = errPublishTimeout
	}

	subscribeTO := opts.SubscribeTimeout

	if subscribeTO == nil {
		subscribeTO = errSubscribeTimeout
	}

	subscribeMultiTO := opts.SubscribeMultiTimeout

	if subscribeMultiTO == nil {
		subscribeMultiTO = errSubscribeMultiTimeout
	}

	unsubscribeTO := opts.UnsubscribeTimeout

	if unsubscribeTO == nil {
		unsubscribeTO = errUnsubscribeTimeout
	}

	return &Client{
		client:                NewClientFunc.Load().(func(*mqtt.ClientOptions) mqtt.Client)(pOpts),
		connectTimeout:        opts.ConnectTimeout,
		writeTimeout:          opts.WriteTimeout,
		publishTimeout:        publishTO,
		subscribeTimeout:      subscribeTO,
		subscribeMultiTimeout: subscribeMultiTO,
		unsubscribeTimeout:    unsubscribeTO,
	}
}

// Paho exposes the underlying Eclipse Paho client.
func (c *Client) Paho() mqtt.Client { return c.client }

// SetPaho replaces the underlying Eclipse Paho client. It is intended for tests.
func (c *Client) SetPaho(client mqtt.Client) { c.client = client }

// WrapPaho builds a client around an existing Paho client, for tests.
func WrapPaho(client mqtt.Client, connectTimeout, writeTimeout time.Duration) *Client {
	return &Client{
		client:                client,
		connectTimeout:        connectTimeout,
		writeTimeout:          writeTimeout,
		publishTimeout:        errPublishTimeout,
		subscribeTimeout:      errSubscribeTimeout,
		subscribeMultiTimeout: errSubscribeMultiTimeout,
		unsubscribeTimeout:    errUnsubscribeTimeout,
	}
}

func defaultNewClientFunc() *atomic.Value {
	v := &atomic.Value{}
	v.Store(mqtt.NewClient)

	return v
}

func (c *Client) Connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	t := c.client.Connect()

	if ctx.Done() != nil {
		wait, cancel := context.WithTimeout(ctx, c.connectTimeout)
		defer cancel()

		select {
		case <-t.Done():
			return t.Error()
		case <-wait.Done():
			if err := ctx.Err(); err != nil {
				return err
			}

			return transport.ErrConnectTimeout
		}
	}

	if !t.WaitTimeout(c.connectTimeout) {
		return transport.ErrConnectTimeout
	}

	return t.Error()
}

func (c *Client) Disconnect(quiesce time.Duration) {
	c.client.Disconnect(uint(quiesce / time.Millisecond))
}

func (c *Client) IsConnected() bool { return c.client.IsConnectionOpen() }

func (c *Client) Publish(ctx context.Context, topic string, qos byte, retained bool, payload []byte) error {
	return c.wait(ctx, c.client.Publish(topic, qos, retained, payload), c.publishTimeout)
}

func (c *Client) Subscribe(ctx context.Context, topic string, qos byte, handler transport.MessageHandler) error {
	return c.wait(ctx, c.client.Subscribe(topic, qos, messageHandler(handler)), c.subscribeTimeout)
}

func (c *Client) SubscribeMultiple(
	ctx context.Context, filters map[string]byte, handler transport.MessageHandler,
) error {
	return c.wait(ctx, c.client.SubscribeMultiple(filters, messageHandler(handler)), c.subscribeMultiTimeout)
}

func (c *Client) Unsubscribe(ctx context.Context, topics ...string) error {
	return c.wait(ctx, c.client.Unsubscribe(topics...), c.unsubscribeTimeout)
}

func (c *Client) wait(ctx context.Context, t mqtt.Token, timeoutErr error) error {
	if ctx.Done() == nil {
		if !t.WaitTimeout(c.writeTimeout) {
			return timeoutErr
		}

		return t.Error()
	}

	wait := ctx

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc

		wait, cancel = context.WithTimeout(ctx, c.writeTimeout)
		defer cancel()
	}

	select {
	case <-t.Done():
		return t.Error()
	case <-wait.Done():
		if err := ctx.Err(); err != nil {
			return err
		}

		return timeoutErr
	}
}

func messageHandler(handler transport.MessageHandler) mqtt.MessageHandler {
	return func(_ mqtt.Client, m mqtt.Message) {
		handler(transport.Delivery{
			Topic:     m.Topic(),
			Payload:   m.Payload(),
			PacketID:  m.MessageID(),
			QoS:       m.Qos(),
			Duplicate: m.Duplicate(),
			Retained:  m.Retained(),
		})
	}
}
