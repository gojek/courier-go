package mqttv5

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"golang.org/x/net/proxy"
)

const (
	// defaultWriteTimeout bounds blocked socket writes on half-open connections.
	defaultWriteTimeout = 5 * time.Second
	// defaultPacketTimeout matches paho.Client's default PacketTimeout when AckTimeout is 0.
	defaultPacketTimeout = 10 * time.Second
	// defaultTCPKeepAlive enables OS-level TCP keepalive probes on broker connections.
	defaultTCPKeepAlive = 30 * time.Second
)

// pingTimeout applies the earlier of the configured ACK budget and v3's default 10s ping timeout.
// This is a deadline after PINGREQ, not v3's periodic watchdog.
func (c *Client) pingTimeout() time.Duration {
	if c.opts.AckTimeout > 0 && c.opts.AckTimeout < defaultPingTimeout {
		return c.opts.AckTimeout
	}

	return defaultPingTimeout
}

func (c *Client) writeTimeout() time.Duration {
	if c.opts.WriteTimeout > 0 {
		return c.opts.WriteTimeout
	}

	packetTimeout := c.opts.AckTimeout
	if packetTimeout <= 0 {
		packetTimeout = defaultPacketTimeout
	}

	if half := packetTimeout / 2; half > 0 && half < defaultWriteTimeout {
		return half
	}

	return defaultWriteTimeout
}

func (c *Client) attemptConnection(ctx context.Context, cfg autopaho.ClientConfig, u *url.URL) (net.Conn, error) {
	var useTLS bool

	switch strings.ToLower(u.Scheme) {
	case "", "mqtt", "tcp":
	case "ssl", "tls", "mqtts", "mqtt+ssl", "tcps":
		useTLS = true
	default:
		return nil, fmt.Errorf("unsupported MQTT broker URL scheme %q", u.Scheme)
	}

	if cfg.ConnectTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConnectTimeout)
		defer cancel()
	}

	// Use Paho's proxy library, including NO_PROXY, while keeping TCP keepalive for both routes.
	dial := proxy.Dial // Also supports registered proxy schemes without DialContext.
	if d, ok := proxy.FromEnvironmentUsing(&net.Dialer{KeepAlive: defaultTCPKeepAlive}).(proxy.ContextDialer); ok {
		dial = d.DialContext
	}

	conn, err := dial(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}

	if useTLS {
		tlsCfg := cfg.TlsCfg.Clone()
		if tlsCfg == nil {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}

		if tlsCfg.ServerName == "" {
			tlsCfg.ServerName = u.Hostname()
		}

		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()

			return nil, err
		}

		conn = tlsConn
	}

	return &writeDeadlineConn{
		Conn:         conn,
		writeTimeout: c.writeTimeout(),
	}, nil
}
