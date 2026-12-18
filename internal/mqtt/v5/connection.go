package mqttv5

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

type connectionManager struct {
	cm     *autopaho.ConnectionManager
	ctx    context.Context
	cancel context.CancelCauseFunc
	ready  chan struct{} // Closed after Courier handles the first CONNACK, not on failure.

	// Only autopaho's connection loop updates the loss backoff.
	lastAttempt time.Time
	lastDelay   time.Duration
}

func (m *connectionManager) initialized() bool {
	select {
	case <-m.ready:
		return true
	default:
		return false
	}
}

// Connect starts or joins a connection manager and waits for initial readiness.
// The wait ending does not stop a manager that is still making progress.
func (c *Client) Connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	m, err := c.startManager()
	if err != nil {
		return err
	}

	wait, cancel := context.WithTimeout(ctx, c.opts.ConnectTimeout)
	defer cancel()

	stop := context.AfterFunc(m.ctx, cancel)
	defer stop()

	err = m.awaitReady(wait)

	if cause := context.Cause(m.ctx); cause != nil {
		if cause != ErrNotStarted {
			// A first-attempt failure must release the client ID before the caller can retry.
			<-m.cm.Done()
		}

		return cause
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return transport.ErrConnectTimeout
	}

	return err
}

func (m *connectionManager) awaitReady(ctx context.Context) error {
	if m.initialized() {
		return nil
	}

	if err := m.cm.AwaitConnection(ctx); err != nil {
		return err
	}

	// Paho signals AwaitConnection before invoking OnConnectionUp with the session result.
	select {
	case <-m.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) startManager() (*connectionManager, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if m := c.manager; m != nil {
		select {
		case <-m.cm.Done():
			// A stopped manager can no longer open a connection with this client ID.
		default:
			return m, nil
		}
	}

	ctx, cancel := context.WithCancelCause(context.Background())
	m := &connectionManager{ctx: ctx, cancel: cancel, ready: make(chan struct{})}

	cm, err := autopaho.NewConnection(ctx, c.config(m))
	if err != nil {
		cancel(err)

		return nil, err
	}

	m.cm, c.manager = cm, m
	c.closed = false
	c.up.Store(false)

	return m, nil
}

func (c *Client) config(m *connectionManager) autopaho.ClientConfig {
	o := c.opts
	secs := o.SessionExpiryInterval / time.Second

	pinger := newTimeoutPinger(c.pingTimeout())
	pinger.SetDebug(c.debug)

	cfg := autopaho.ClientConfig{
		Debug:                         c.debug,
		Errors:                        c.errs,
		PahoDebug:                     c.debug,
		PahoErrors:                    c.errs,
		TlsCfg:                        o.TLSConfig,
		KeepAlive:                     uint16(o.KeepAlive / time.Second),
		CleanStartOnInitialConnection: o.CleanStart,
		SessionExpiryInterval:         uint32(min(max(secs, 0), math.MaxUint32)),
		ConnectTimeout:                o.ConnectTimeout,
		ReconnectBackoff:              c.reconnectBackoff(m),
		ConnectPacketBuilder: func(p *paho.Connect, _ *url.URL) (*paho.Connect, error) {
			if err := m.ctx.Err(); err != nil {
				return nil, err
			}

			return c.credentials(p), nil
		},
		OnConnectionUp: func(_ *autopaho.ConnectionManager, ack *paho.Connack) { c.connectionUp(m, ack) },
		OnConnectError: func(err error) {
			if m.initialized() {
				go c.notifyReconnecting(m)
			} else if !o.ConnectRetry {
				m.cancel(err)
			}
		},
		AttemptConnection: c.attemptConnection,
		ClientConfig: paho.ClientConfig{
			ClientID:                   o.ClientID,
			PacketTimeout:              o.AckTimeout,
			EnableManualAcknowledgment: o.AutoAckDisabled,
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(pr paho.PublishReceived) (bool, error) { return c.route(m, pr) },
			},
			OnClientError: func(err error) { c.connectionLost(m, err) },
			OnServerDisconnect: func(d *paho.Disconnect) {
				c.connectionLost(m, fmt.Errorf("courier: server disconnected, reason code 0x%x", d.ReasonCode))
			},
			PingHandler: pinger,
		},
	}

	if o.Server != nil {
		cfg.ServerUrls = []*url.URL{o.Server}
	}

	return cfg
}

func (c *Client) connectionUp(m *connectionManager, ack *paho.Connack) {
	c.mu.Lock()
	if c.closed || c.manager != m {
		c.mu.Unlock()

		return
	}

	c.up.Store(true)

	c.connection++

	if c.session == 0 || !ack.SessionPresent {
		c.session++
	}

	connection := c.connection

	if !m.initialized() {
		close(m.ready)
	}
	c.mu.Unlock()

	go func() {
		c.resubscribe(m, connection, ack.SessionPresent)

		c.mu.Lock()
		current := c.manager == m && c.connection == connection && c.up.Load()
		c.mu.Unlock()

		if current && c.opts.OnConnect != nil {
			c.opts.OnConnect()
		}
	}()
}

// ReconnectBackoff lets Paho schedule attempts, using Courier's separate initial and post-loss policies.
func (c *Client) reconnectBackoff(m *connectionManager) autopaho.Backoff {
	interval := c.opts.ConnectRetryInterval
	if interval <= 0 {
		interval = defaultConnectRetryInterval
	}

	initial := autopaho.NewConstantBackoff(interval)

	return func(attempt int) time.Duration {
		if !m.initialized() {
			return initial(attempt)
		}

		if !c.opts.AutoReconnect {
			// OnClientError is asynchronous in this Paho version; stop before its next dial.
			m.cancel(ErrNotStarted)

			return 0
		}

		return m.lossBackoff(c.opts.MaxReconnectInterval)
	}
}

// lossBackoff preserves Courier's delay across rapid reconnects; Paho's attempt count resets on every CONNACK.
func (m *connectionManager) lossBackoff(maxDelay time.Duration) time.Duration {
	if maxDelay <= 0 {
		maxDelay = defaultMaxReconnectInterval
	}

	now := nowFunc()
	if now.Sub(m.lastAttempt) > 2*stableConnection+m.lastDelay {
		m.lastAttempt, m.lastDelay = now, 0

		return 0
	}

	m.lastAttempt = now

	switch {
	case m.lastDelay <= 0:
		m.lastDelay = min(time.Second, maxDelay)
	case m.lastDelay >= maxDelay-m.lastDelay:
		m.lastDelay = maxDelay
	default:
		m.lastDelay *= 2
	}

	return m.lastDelay
}

// credentials is called for every connection attempt so refreshed credentials are used.
func (c *Client) credentials(connect *paho.Connect) *paho.Connect {
	username, password := c.opts.Username, c.opts.Password
	if c.opts.CredentialsProvider != nil {
		username, password = c.opts.CredentialsProvider()
	}

	if username != "" {
		connect.UsernameFlag, connect.Username = true, username
	}

	if password != "" {
		connect.PasswordFlag, connect.Password = true, []byte(password)
	}

	return connect
}

func (c *Client) notifyReconnecting(m *connectionManager) {
	c.mu.Lock()
	current := c.manager == m && !c.closed
	c.mu.Unlock()

	if current && c.opts.AutoReconnect && c.opts.OnReconnecting != nil {
		c.opts.OnReconnecting()
	}
}

func (c *Client) connectionLost(m *connectionManager, err error) {
	c.mu.Lock()
	current := c.manager == m && !c.closed && c.up.Swap(false)
	c.mu.Unlock()

	if !current {
		return
	}

	if c.opts.OnConnectionLost != nil {
		c.opts.OnConnectionLost(err)
	}

	c.notifyReconnecting(m)
}

// Disconnect ends the connection, waiting up to quiesce for a clean shutdown.
func (c *Client) Disconnect(quiesce time.Duration) {
	c.mu.Lock()
	c.closed = true
	c.up.Store(false)
	m := c.manager
	c.mu.Unlock()

	if m == nil {
		return
	}

	m.cancel(ErrNotStarted)

	ctx, cancel := context.WithTimeout(context.Background(), quiesce)
	defer cancel()

	_ = m.cm.Disconnect(ctx)
}
