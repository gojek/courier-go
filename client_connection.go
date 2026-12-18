package courier

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/gojek/courier-go/internal/mqtt/transport"
	"github.com/gojek/courier-go/internal/mqtt/v4"
	"github.com/gojek/courier-go/internal/mqtt/v5"
	mqtt "github.com/gojek/paho.mqtt.golang"
)

// brokerConnection pairs the driver with the Courier metadata for one physical connection.
type brokerConnection struct {
	transport.Connection
	info MQTTClientInfo
}

func (cc *brokerConnection) connect(ctx context.Context) error {
	err := cc.Connect(ctx)
	if errors.Is(err, transport.ErrConnectTimeout) {
		return ErrConnectTimeout
	}

	return err
}

// publish sends the MQTT v5 properties carried by ctx when the driver supports them, MQTT v3.1.1 ignores them.
func (cc *brokerConnection) publish(
	ctx context.Context, topic string, qos byte, retained bool, payload []byte,
) error {
	if pp, ok := cc.Connection.(transport.PropertyPublisher); ok {
		return pp.PublishWithProperties(ctx, topic, qos, retained, payload, publishPropsFromContext(ctx))
	}

	return cc.Publish(ctx, topic, qos, retained, payload)
}

func (c *Client) newMQTTClient(o *clientOptions, idSuffix string) *brokerConnection {
	id := o.clientID
	if id == "" {
		id, _ = os.Hostname()
	}

	username, password := o.username, o.password

	var refresh func() (string, string)

	if o.credentialFetcher != nil {
		username, password = initialCredentials(o)
		refresh = credentialsRefresher(o)
	}

	// Match v3's AddBroker behaviour: an invalid URL is reported as no server when starting.
	server, _ := url.Parse(formatAddressWithProtocol(o))
	cc := &brokerConnection{info: MQTTClientInfo{
		Addresses:     brokerAddresses(server),
		ClientID:      id + idSuffix,
		Username:      username,
		ResumeSubs:    o.resumeSubscriptions,
		CleanSession:  o.cleanSession,
		AutoReconnect: o.autoReconnect,
	}}

	if o.mqttVersion == MQTTv5 {
		cc.Connection = mqttv5.New(mqttv5.Options{
			Server:                server,
			ClientID:              cc.info.ClientID,
			Username:              username,
			Password:              password,
			CredentialsProvider:   refresh,
			TLSConfig:             o.tlsConfig,
			KeepAlive:             o.keepAlive,
			ConnectTimeout:        o.connectTimeout,
			AckTimeout:            o.ackTimeout,
			ConnectRetry:          o.connectRetryPolicy.enabled,
			ConnectRetryInterval:  o.connectRetryPolicy.interval,
			AutoReconnect:         o.autoReconnect,
			MaxReconnectInterval:  o.maxReconnectInterval,
			CleanStart:            o.cleanStart,
			SessionExpiryInterval: o.sessionExpiryInterval,
			AutoAckDisabled:       o.autoAckDisabled,
			LogLevel:              v5LogLevel(o.pahoLogLevel),
			WriteTimeout:          o.v5WriteTimeout(),
			OnConnect:             c.onConnect,
			OnConnectionLost:      func(err error) { c.onConnectionLost(cc, err) },
			OnReconnecting:        func() { c.onReconnecting(cc.info.ClientID) },
		})
	} else {
		cc.Connection = mqttv4.New(mqttv4.Options{
			Broker:                formatAddressWithProtocol(o),
			ClientID:              cc.info.ClientID,
			Username:              cc.info.Username,
			Password:              password,
			CredentialsProvider:   refresh,
			ConnectRetry:          o.connectRetryPolicy.enabled,
			ConnectRetryInterval:  o.connectRetryPolicy.interval,
			ResumeSubs:            o.resumeSubscriptions,
			TLSConfig:             o.tlsConfig,
			AutoReconnect:         o.autoReconnect,
			CleanSession:          o.cleanSession,
			OrderMatters:          o.maintainOrder,
			KeepAlive:             o.keepAlive,
			ConnectTimeout:        o.connectTimeout,
			MaxReconnectInterval:  o.maxReconnectInterval,
			WriteTimeout:          o.writeTimeout,
			PahoLogLevel:          o.pahoLogLevel,
			AckTimeout:            o.ackTimeout,
			PublishTimeout:        ErrPublishTimeout,
			SubscribeTimeout:      ErrSubscribeTimeout,
			SubscribeMultiTimeout: ErrSubscribeMultipleTimeout,
			UnsubscribeTimeout:    ErrUnsubscribeTimeout,
			OnConnect:             c.onConnect,
			OnConnectionLost:      func(err error) { c.onConnectionLost(cc, err) },
			OnReconnecting:        func(id string) { c.onReconnecting(id) },
		})
	}

	return cc
}

func (o *clientOptions) v5WriteTimeout() time.Duration {
	if o.writeTimeoutSet {
		return o.writeTimeout
	}

	return 0
}

func v5LogLevel(level mqtt.LogLevel) mqttv5.LogLevel {
	switch level {
	case mqtt.LogLevelDebug:
		return mqttv5.LogLevelDebug
	case mqtt.LogLevelWarn:
		return mqttv5.LogLevelWarn
	case mqtt.LogLevelError:
		return mqttv5.LogLevelError
	default:
		return mqttv5.LogLevelDefault
	}
}

func brokerAddresses(server *url.URL) []TCPAddress {
	if server == nil {
		return nil
	}

	port, _ := strconv.Atoi(server.Port())

	return []TCPAddress{{Host: server.Hostname(), Port: uint16(port)}}
}

func clientIDMapper(cc *brokerConnection) string {
	if cc == nil {
		return "<nil-client>"
	}

	return cc.info.ClientID
}

func operationError(ctx context.Context, err, timeoutErr error) error {
	if _, ok := ctx.Deadline(); !ok && errors.Is(err, context.DeadlineExceeded) {
		return timeoutErr
	}

	return err
}

func formatAddressWithProtocol(opts *clientOptions) string {
	if opts.tlsConfig != nil {
		return fmt.Sprintf("tls://%s", opts.brokerAddress)
	}

	return fmt.Sprintf("tcp://%s", opts.brokerAddress)
}

func (c *Client) onReconnecting(id string) {
	if c.options.logger != nil {
		c.options.logger.Info(context.Background(), "reconnecting", map[string]any{"client_id": id})
	}

	if c.options.onReconnectHandler != nil {
		c.options.onReconnectHandler(c)
	}
}

func (c *Client) onConnectionLost(cc *brokerConnection, err error) {
	if c.options.logger != nil {
		c.options.logger.Error(context.Background(), err, map[string]any{
			"message":   "connection lost",
			"client_id": clientIDMapper(cc),
		})
	}

	c.removeStoredSubsCalled(cc)

	if c.options.onConnectionLostHandler != nil {
		c.options.onConnectionLostHandler(err)
	}
}

func (c *Client) onConnect() {
	if c.options.onConnectHandler != nil {
		c.options.onConnectHandler(c)
	}
}
