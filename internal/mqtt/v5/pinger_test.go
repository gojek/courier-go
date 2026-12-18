package mqttv5

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV5_PingerDebugWiring(t *testing.T) {
	debug := &capturePrinter{}
	v := New(Options{})
	v.debug = debug

	pinger := v.config(&connectionManager{}).ClientConfig.PingHandler
	require.NoError(t, pinger.Run(context.Background(), nil, 0))
	assert.Contains(t, debug.snapshot(), "timeoutPinger Run() returning immediately due to keepAlive == 0")
}

func TestTimeoutPingerWaitsForPingResp(t *testing.T) {
	for _, respond := range []bool{true, false} {
		t.Run(map[bool]string{true: "response", false: "timeout"}[respond], func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			defer func() { _ = clientConn.Close() }()
			defer func() { _ = serverConn.Close() }()

			pinger := newTimeoutPinger(100 * time.Millisecond)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			pingReceived := make(chan error, 1)
			go func() {
				packet, err := packets.ReadPacket(serverConn)
				if err == nil && packet.Type != packets.PINGREQ {
					err = errors.New("unexpected MQTT packet")
				}
				if err == nil && respond {
					pinger.PingResp()
				}
				pingReceived <- err
			}()

			runDone := make(chan error, 1)
			go func() { runDone <- pinger.Run(ctx, clientConn, 1) }()

			select {
			case err := <-pingReceived:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("pinger did not write PINGREQ")
			}

			if respond {
				select {
				case err := <-runDone:
					t.Fatalf("pinger exited before context cancellation: %v", err)
				case <-time.After(150 * time.Millisecond):
				}
				cancel()
			}

			select {
			case err := <-runDone:
				if respond {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, "PINGRESP timeout")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("pinger did not finish waiting for PINGRESP")
			}
		})
	}
}

func TestTimeoutPinger_Guards(t *testing.T) {
	t.Run("keepAlive zero returns nil immediately", func(t *testing.T) {
		p := newTimeoutPinger(time.Second)
		assert.NoError(t, p.Run(context.Background(), nil, 0))
	})

	t.Run("nil conn returns error", func(t *testing.T) {
		p := newTimeoutPinger(time.Second)
		assert.ErrorContains(t, p.Run(context.Background(), nil, 1), "conn is nil")
	})

	t.Run("non-positive timeout falls back to default", func(t *testing.T) {
		assert.Equal(t, defaultPingTimeout, newTimeoutPinger(0).respTimeout)
		assert.Equal(t, defaultPingTimeout, newTimeoutPinger(-time.Second).respTimeout)
		assert.Equal(t, defaultPingTimeout, (&timeoutPinger{}).effectiveRespTimeout())
	})

	t.Run("concurrent Run is rejected", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		defer func() { _ = clientConn.Close() }()
		defer func() { _ = serverConn.Close() }()

		p := newTimeoutPinger(100 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- p.Run(ctx, clientConn, 60) }()

		require.Eventually(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()

			return p.running
		}, time.Second, 5*time.Millisecond)

		err := p.Run(ctx, clientConn, 60)
		require.ErrorContains(t, err, "already in progress")

		cancel()
		require.NoError(t, <-done)
	})
}

func TestTimeoutPinger_BidirectionalActivityDefersPing(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	p := newTimeoutPinger(200 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pingCh := make(chan struct{}, 2)
	go func() {
		for {
			pkt, err := packets.ReadPacket(serverConn)
			if err != nil {
				return
			}
			if pkt.Type == packets.PINGREQ {
				pingCh <- struct{}{}
				p.PingResp()
			}
		}
	}()

	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, clientConn, 1) }()

	// Record bidirectional traffic midway through the 1s keepAlive interval.
	time.Sleep(500 * time.Millisecond)
	p.PacketSent()
	p.PacketReceived()

	// At t~1.15s (only 650ms after bidirectional activity), no PINGREQ should have been sent yet.
	select {
	case <-pingCh:
		t.Fatal("PINGREQ was sent despite recent bidirectional activity")
	case <-time.After(650 * time.Millisecond):
	}

	// By t~1.5s (1s after last activity), a PINGREQ must be sent.
	select {
	case <-pingCh:
	case <-time.After(time.Second):
		t.Fatal("PINGREQ was not sent after idle interval")
	}

	cancel()
	require.NoError(t, <-done)
}

func TestTimeoutPinger_OneWayTrafficStillPings(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	p := newTimeoutPinger(200 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pingCh := make(chan struct{}, 1)
	go func() {
		pkt, err := packets.ReadPacket(serverConn)
		if err == nil && pkt.Type == packets.PINGREQ {
			pingCh <- struct{}{}
			p.PingResp()
		}
	}()

	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, clientConn, 1) }()

	// Only outbound packets (e.g. QoS 0 publishes on a half-open socket); no PacketReceived.
	time.Sleep(500 * time.Millisecond)
	p.PacketSent()

	select {
	case <-pingCh:
	case <-time.After(time.Second):
		t.Fatal("PINGREQ should still be sent when only outbound packets occurred")
	}

	cancel()
	require.NoError(t, <-done)
}

func TestTimeoutPinger_ReusableAcrossReconnects(t *testing.T) {
	p := newTimeoutPinger(100 * time.Millisecond)
	dbg := &capturePrinter{}
	p.SetDebug(dbg)
	p.SetDebug(nil)
	p.SetDebug(dbg)

	for attempt := 0; attempt < 2; attempt++ {
		clientConn, serverConn := net.Pipe()

		ctx, cancel := context.WithCancel(context.Background())
		pingSeen := make(chan struct{}, 1)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkt, err := packets.ReadPacket(serverConn)
			if err == nil && pkt.Type == packets.PINGREQ {
				pingSeen <- struct{}{}
				p.PingResp()
			}
		}()

		done := make(chan error, 1)
		go func() { done <- p.Run(ctx, clientConn, 1) }()

		select {
		case <-pingSeen:
		case <-time.After(2 * time.Second):
			t.Fatalf("attempt %d: did not receive PINGREQ", attempt)
		}

		cancel()
		require.NoError(t, <-done)
		_ = clientConn.Close()
		_ = serverConn.Close()
		wg.Wait()
	}
}

func TestTimeoutPinger_WriteErrorAndShutdown(t *testing.T) {
	t.Run("write error returns error when context is active", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		_ = serverConn.Close()
		defer func() { _ = clientConn.Close() }()

		p := newTimeoutPinger(100 * time.Millisecond)
		dbg := &capturePrinter{}
		p.SetDebug(dbg)

		err := p.Run(context.Background(), clientConn, 1)
		require.ErrorContains(t, err, "failed to write PINGREQ")
		assert.NotEmpty(t, dbg.lines)
	})

	t.Run("write error after context cancel returns nil", func(t *testing.T) {
		p := newTimeoutPinger(100 * time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		spy := &spyConn{writeErr: errors.New("closed")}
		err := p.sendAndAwaitPing(ctx, spy, make(chan struct{}, 1), 100*time.Millisecond)
		assert.NoError(t, err)
	})
}
