package courier

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClientNotInitialized is returned when the client is not initialized
var ErrClientNotInitialized = errors.New("courier: client not initialized")

// Client allows to communicate with an MQTT broker
type Client struct {
	options *clientOptions

	subscriptions  map[string]*subscriptionMeta
	mqttClient     *brokerConnection
	mqttClients    map[string]*internalState
	orderedClients []*internalState

	publisher      Publisher
	subscriber     Subscriber
	unsubscriber   Unsubscriber
	stopHandler    Stopper
	pMiddlewares   []publishMiddleware
	sMiddlewares   []subscribeMiddleware
	usMiddlewares  []unsubscribeMiddleware
	stopMiddleware stopMiddleware

	rrCounter         *atomicCounter
	multiConnRevision atomic.Uint64
	rndPool           *sync.Pool
	clientMu          sync.RWMutex
	subMu             sync.RWMutex

	stopInfoEmitter context.CancelFunc
}

// NewClient creates the Client struct with the clientOptions provided,
// it can return error when prometheus.DefaultRegisterer has already
// been used to register the collected metrics
func NewClient(opts ...ClientOption) (*Client, error) {
	co := defaultClientOptions()

	for _, opt := range opts {
		opt.apply(co)
	}

	if len(co.brokerAddress) == 0 && co.resolver == nil {
		return nil, fmt.Errorf("at least WithAddress or WithResolver ClientOption should be used")
	}

	if co.mqttVersion != MQTTv311 && co.mqttVersion != MQTTv5 {
		return nil, fmt.Errorf("unsupported MQTT version: %d", co.mqttVersion)
	}

	if co.poolEnabled && co.multiConnectionMode {
		return nil, fmt.Errorf("poolEnabled and multiConnectionMode cannot be used together")
	}

	if co.infoEmitterCfg != nil && co.infoEmitterCfg.Emitter != nil && co.infoEmitterCfg.Interval.Seconds() < 1 {
		return nil, fmt.Errorf("client info emitter interval must be greater than or equal to 1s")
	}

	c := &Client{
		options:       co,
		subscriptions: map[string]*subscriptionMeta{},
		rrCounter:     &atomicCounter{value: 0},
		rndPool: &sync.Pool{New: func() any {
			return rand.New(rand.NewSource(time.Now().UnixNano()))
		}},
	}

	if len(co.brokerAddress) != 0 {
		if co.poolEnabled {
			c.initializeConnectionPool()
		} else {
			c.mqttClient = c.newMQTTClient(c.options, "")
		}
	}

	c.publisher = publishHandler(c)
	c.subscriber = subscriberFuncs(c)
	c.unsubscriber = unsubscriberHandler(c)
	c.stopHandler = stopHandlerFunc(c)

	return c, nil
}

// IsConnected checks whether the client is connected to the broker
func (c *Client) IsConnected() bool {
	val := &atomic.Bool{}

	return c.execute(context.Background(), func(cc *brokerConnection) error {
		if cc.IsConnected() {
			val.CompareAndSwap(false, true)
		}

		return nil
	}, execAll) == nil && val.Load()
}

// Start will attempt to connect to the broker.
func (c *Client) Start() error {
	if c.options.resolver != nil {
		return c.runResolver()
	}

	return c.runConnect()
}

// Stop will disconnect from the broker and finish up any pending work on internal
// communication workers. This can only block until the period configured with
// the ClientOption WithGracefulShutdownPeriod.
func (c *Client) Stop() { _ = c.stopHandler.Stop() }

// Run will start running the Client. This makes Client compatible with github.com/gojekfarm/xrun package.
// https://pkg.go.dev/github.com/gojekfarm/xrun
func (c *Client) Run(ctx context.Context) error {
	if c.options.startOptions != nil {
		exponentialStartStrategy(ctx, c, c.options.startOptions)
	} else {
		if err := c.Start(); err != nil {
			return err
		}
	}

	<-ctx.Done()

	return c.stop()
}

func (c *Client) stop() error {
	err := c.execute(context.Background(), func(cc *brokerConnection) error {
		cc.Disconnect(c.options.gracefulShutdownPeriod)

		return nil
	}, execAll)

	if c.stopInfoEmitter != nil {
		c.stopInfoEmitter()
	}

	if err == nil {
		c.clientMu.Lock()
		defer c.clientMu.Unlock()

		c.mqttClient = nil
		c.mqttClients = nil
		c.orderedClients = nil
	}

	return err
}

func (c *Client) handleInfoEmitter() {
	if c.options.infoEmitterCfg != nil && c.options.infoEmitterCfg.Emitter != nil {
		ctx, cancel := context.WithCancel(context.Background())
		c.stopInfoEmitter = cancel

		go c.runBrokerInfoEmitter(ctx)
	}
}

func (c *Client) runResolver() error {
	// try first connect attempt on start, then start a watcher on channel
	select {
	case <-time.After(c.options.connectTimeout):
		return ErrConnectTimeout
	case addrs := <-c.options.resolver.UpdateChan():
		if err := c.attemptConnections(addrs); err != nil {
			return err
		}
	}

	c.handleInfoEmitter()

	go c.watchAddressUpdates(c.options.resolver)

	return nil
}

func (c *Client) runConnect() error {
	ctx := context.Background()

	err := c.execute(ctx, func(cc *brokerConnection) error {
		return cc.connect(ctx)
	}, execAll)

	if err != nil {
		return err
	}

	c.handleInfoEmitter()

	return nil
}

func (c *Client) attemptSingleConnection(addrs []TCPAddress) error {
	if len(addrs) == 0 {
		c.reloadClient(nil)

		return nil
	}

	cc := c.newClient(addrs)
	c.reloadClient(cc)

	return c.resumeSubscriptions()
}

func (c *Client) removeStoredSubsCalled(cc *brokerConnection) {
	c.clientMu.RLock()
	defer c.clientMu.RUnlock()

	for _, v := range c.mqttClients {
		if v.client == cc {
			v.mu.Lock()
			v.subsCalled.Delete(v.subsCalled.Values()...)
			v.mu.Unlock()
		}
	}
}

// KeepAlive returns the keep alive duration configured for the client
func (c *Client) KeepAlive() time.Duration {
	return c.options.keepAlive
}

// WriteTimeout returns the write timeout duration configured for the client
func (c *Client) WriteTimeout() time.Duration {
	return c.options.writeTimeout
}

// ConnectTimeout returns the connect timeout duration configured for the client
func (c *Client) ConnectTimeout() time.Duration {
	return c.options.connectTimeout
}

// AckTimeout returns the ack timeout duration configured for the client
func (c *Client) AckTimeout() time.Duration {
	return c.options.ackTimeout
}

// PoolSize returns the size of the connection pool configured for the client
func (c *Client) PoolSize() int {
	return c.options.poolSize
}
