package mqttv5

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV5_TimeoutDerivation(t *testing.T) {
	t.Run("pingTimeout matches v3 min(AckTimeout, 10s) semantics", func(t *testing.T) {
		assert.Equal(t, defaultPingTimeout, New(Options{}).pingTimeout())
		assert.Equal(t, 2*time.Second, New(Options{AckTimeout: 2 * time.Second}).pingTimeout())
		assert.Equal(t, defaultPingTimeout, New(Options{AckTimeout: 30 * time.Second}).pingTimeout())

		cfg := New(Options{AckTimeout: 3 * time.Second}).config(&connectionManager{})
		pinger, ok := cfg.PingHandler.(*timeoutPinger)
		require.True(t, ok)
		assert.Equal(t, 3*time.Second, pinger.respTimeout)
	})

	t.Run("writeTimeout defaults below PacketTimeout and respects explicit override", func(t *testing.T) {
		assert.Equal(t, defaultWriteTimeout, New(Options{}).writeTimeout())
		assert.Equal(t, 2*time.Second, New(Options{AckTimeout: 4 * time.Second}).writeTimeout())
		assert.Equal(t, 8*time.Second, New(Options{
			AckTimeout:   4 * time.Second,
			WriteTimeout: 8 * time.Second,
		}).writeTimeout())
	})
}

func TestV5_AttemptConnection(t *testing.T) {
	t.Run("tcp wraps connection with writeDeadlineConn", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = ln.Close() }()

		go func() {
			c, acceptErr := ln.Accept()
			if acceptErr == nil {
				_ = c.Close()
			}
		}()

		c := New(Options{AckTimeout: 4 * time.Second})
		u := &url.URL{Scheme: "tcp", Host: ln.Addr().String()}
		conn, err := c.attemptConnection(context.Background(), autopaho.ClientConfig{ConnectTimeout: time.Second}, u)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()

		wc, ok := conn.(*writeDeadlineConn)
		require.True(t, ok)
		assert.Equal(t, 2*time.Second, wc.writeTimeout)
	})

	t.Run("tls wraps tls.Conn with writeDeadlineConn", func(t *testing.T) {
		broker := httptest.NewTLSServer(nil)
		defer broker.Close()

		roots := x509.NewCertPool()
		roots.AddCert(broker.Certificate())

		c := New(Options{WriteTimeout: 3 * time.Second})
		u := &url.URL{Scheme: "tls", Host: broker.Listener.Addr().String()}
		cfg := autopaho.ClientConfig{
			ConnectTimeout: time.Second,
			TlsCfg:         &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		}
		conn, err := c.attemptConnection(context.Background(), cfg, u)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()

		wc, ok := conn.(*writeDeadlineConn)
		require.True(t, ok)
		assert.Equal(t, 3*time.Second, wc.writeTimeout)
		_, isTLS := wc.Conn.(*tls.Conn)
		assert.True(t, isTLS)
	})

	t.Run("unsupported scheme returns error", func(t *testing.T) {
		c := New(Options{})
		_, err := c.attemptConnection(context.Background(), autopaho.ClientConfig{}, &url.URL{Scheme: "ws", Host: "127.0.0.1:1883"})
		require.ErrorContains(t, err, "unsupported MQTT broker URL scheme")
	})
}

func TestV5_AttemptConnectionProxy(t *testing.T) {
	// x/net/proxy caches the environment on first use. Isolate these settings from other tests.
	const child = "COURIER_TEST_PROXY_CHILD"
	if os.Getenv(child) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV5_AttemptConnectionProxy$")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)

		return
	}

	proxyListener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = proxyListener.Close() }()

	broker := httptest.NewTLSServer(nil)
	defer broker.Close()
	target := broker.Listener.Addr().(*net.TCPAddr)

	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "socks5://"+proxyListener.Addr().String())
	t.Setenv("NO_PROXY", "localhost")
	t.Setenv("no_proxy", "")

	roots := x509.NewCertPool()
	roots.AddCert(broker.Certificate())
	cfg := autopaho.ClientConfig{
		ConnectTimeout: 2 * time.Second,
		TlsCfg:         &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	v := New(Options{})

	for _, tt := range []struct {
		name, scheme string
		reply        byte
	}{
		{name: "TCP", scheme: "tcp"},
		{name: "TLS", scheme: "tls"},
		{name: "refused", scheme: "tcp", reply: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, proxyListener.SetDeadline(time.Now().Add(3*time.Second)))
			served := make(chan error, 1)
			go func() {
				var tlsCfg *tls.Config
				if tt.scheme == "tls" {
					tlsCfg = broker.TLS
				}
				served <- serveSOCKS(proxyListener, target, tt.reply, tlsCfg)
			}()

			conn, err := v.attemptConnection(context.Background(), cfg, &url.URL{
				Scheme: tt.scheme, Host: target.String(),
			})
			if tt.reply == 0 {
				require.NoError(t, err)
				require.Equal(t, proxyListener.Addr().String(), conn.RemoteAddr().String())
				require.NoError(t, conn.Close())
			} else {
				require.ErrorContains(t, err, "connection refused")
				require.Nil(t, conn)
			}

			require.NoError(t, <-served)
		})
	}

	require.Empty(t, cfg.TlsCfg.ServerName, "must not mutate the caller's TLS config")
	direct, err := v.attemptConnection(context.Background(), cfg, &url.URL{
		Scheme: "tcp", Host: net.JoinHostPort("localhost", strconv.Itoa(target.Port)),
	})
	require.NoError(t, err)
	require.Equal(t, target.String(), direct.RemoteAddr().String(), "NO_PROXY must use the direct dialer")
	require.NoError(t, direct.Close())
}

// serveSOCKS accepts one synthetic SOCKS5 handshake and optionally terminates TLS itself.
func serveSOCKS(ln net.Listener, target *net.TCPAddr, reply byte, tlsCfg *tls.Config) error {
	conn, err := ln.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}

	var request [10]byte
	if _, err := io.ReadFull(conn, request[:3]); err != nil {
		return err
	}
	if !bytes.Equal(request[:3], []byte{5, 1, 0}) {
		return fmt.Errorf("unexpected SOCKS5 greeting %v", request[:3])
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, request[:]); err != nil {
		return err
	}
	want := binary.BigEndian.AppendUint16(append([]byte{5, 1, 0, 1}, target.IP.To4()...), uint16(target.Port))
	if !bytes.Equal(request[:], want) {
		return fmt.Errorf("SOCKS5 CONNECT %v, want %v", request, want)
	}
	if _, err := conn.Write([]byte{5, reply, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return err
	}
	if tlsCfg != nil {
		return tls.Server(conn, tlsCfg).Handshake()
	}

	return nil
}
