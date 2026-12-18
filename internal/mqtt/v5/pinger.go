package mqttv5

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"
	"github.com/eclipse/paho.golang/paho/log"
)

// defaultPingTimeout matches MQTT v3's default PingTimeout (10s).
const defaultPingTimeout = 10 * time.Second

var _ paho.Pinger = (*timeoutPinger)(nil)

// timeoutPinger implements paho.Pinger by tracking bidirectional packet activity like
// paho.DefaultPinger, while enforcing a bounded PINGRESP timeout after sending PINGREQ.
type timeoutPinger struct {
	respTimeout time.Duration

	mu                 sync.Mutex
	running            bool
	respCh             chan struct{}
	lastPacketSent     time.Time
	lastPacketReceived time.Time
	debug              log.Logger
	now                func() time.Time
}

// newTimeoutPinger creates a timeoutPinger with the given PINGRESP timeout.
// Non-positive durations fall back to defaultPingTimeout.
func newTimeoutPinger(respTimeout time.Duration) *timeoutPinger {
	if respTimeout <= 0 {
		respTimeout = defaultPingTimeout
	}

	return &timeoutPinger{
		respTimeout: respTimeout,
		debug:       log.NOOPLogger{},
		now:         time.Now,
	}
}

// Run is invoked by paho.Client for each new connection.
// Returning a non-nil error triggers connection teardown and autopaho reconnect.
func (p *timeoutPinger) Run(ctx context.Context, conn net.Conn, keepAlive uint16) error {
	if keepAlive == 0 {
		p.debugLogger().Println("timeoutPinger Run() returning immediately due to keepAlive == 0")

		return nil
	}

	if conn == nil {
		return errors.New("conn is nil")
	}

	respCh, err := p.startRun()
	if err != nil {
		return err
	}

	defer p.finishRun(respCh)

	interval := time.Duration(keepAlive) * time.Second
	respTimeout := p.effectiveRespTimeout()

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			if wait := p.remainingBeforePing(interval); wait > 0 {
				timer.Reset(wait)

				continue
			}

			if err := p.sendAndAwaitPing(ctx, conn, respCh, respTimeout); err != nil {
				return err
			}

			timer.Reset(interval)
		}
	}
}

// PacketSent records that an MQTT control packet was written to the broker.
func (p *timeoutPinger) PacketSent() {
	now := p.nowTime()

	p.mu.Lock()
	p.lastPacketSent = now
	p.mu.Unlock()
}

// PacketReceived records that an MQTT control packet was received from the broker.
func (p *timeoutPinger) PacketReceived() {
	now := p.nowTime()

	p.mu.Lock()
	p.lastPacketReceived = now
	p.mu.Unlock()
}

// PingResp is called by paho.Client when a PINGRESP packet arrives.
func (p *timeoutPinger) PingResp() {
	now := p.nowTime()

	p.mu.Lock()
	p.lastPacketReceived = now
	ch := p.respCh
	p.mu.Unlock()

	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// SetDebug sets the logger used for pinger debug output.
func (p *timeoutPinger) SetDebug(debug log.Logger) {
	if debug == nil {
		debug = log.NOOPLogger{}
	}

	p.mu.Lock()
	p.debug = debug
	p.mu.Unlock()
}

func (p *timeoutPinger) startRun() (chan struct{}, error) {
	now := p.nowTime()
	respCh := make(chan struct{}, 1)

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.running {
		return nil, errors.New("Run() already in progress")
	}

	p.running = true
	p.respCh = respCh
	p.lastPacketSent = now
	p.lastPacketReceived = now

	return respCh, nil
}

func (p *timeoutPinger) finishRun(respCh chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.running = false
	if p.respCh == respCh {
		p.respCh = nil
	}
}

func (p *timeoutPinger) remainingBeforePing(interval time.Duration) time.Duration {
	now := p.nowTime()

	p.mu.Lock()

	oldest := p.lastPacketSent
	if p.lastPacketReceived.Before(oldest) {
		oldest = p.lastPacketReceived
	}

	p.mu.Unlock()

	pingDue := oldest.Add(interval)
	if now.Before(pingDue) {
		return pingDue.Sub(now)
	}

	return 0
}

func (p *timeoutPinger) sendAndAwaitPing(
	ctx context.Context, conn net.Conn, respCh <-chan struct{}, respTimeout time.Duration,
) error {
	// Drain any stale response signal before sending PINGREQ.
	select {
	case <-respCh:
	default:
	}

	ping := packets.NewControlPacket(packets.PINGREQ)
	if _, err := ping.WriteTo(conn); err != nil {
		if ctx.Err() != nil {
			return nil
		}

		p.debugLogger().Printf("timeoutPinger packet write error: %v", err)

		return fmt.Errorf("failed to write PINGREQ: %w", err)
	}

	p.PacketSent()

	respTimer := time.NewTimer(respTimeout)
	defer respTimer.Stop()

	select {
	case <-ctx.Done():
		return nil
	case <-respCh:
		return nil
	case <-respTimer.C:
		p.debugLogger().Printf("timeoutPinger PINGRESP timeout")

		return errors.New("PINGRESP timeout exceeded")
	}
}

func (p *timeoutPinger) effectiveRespTimeout() time.Duration {
	if p.respTimeout > 0 {
		return p.respTimeout
	}

	return defaultPingTimeout
}

func (p *timeoutPinger) debugLogger() log.Logger {
	p.mu.Lock()
	d := p.debug
	p.mu.Unlock()

	if d == nil {
		return log.NOOPLogger{}
	}

	return d
}

func (p *timeoutPinger) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}

	return time.Now()
}
