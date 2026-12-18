package mqttv5

import (
	"errors"
	"net"
	"os"
	"sync"
	"time"
)

// writeDeadlineConn wraps a net.Conn to enforce a per-write deadline and provide
// packet-level write serialisation via sync.Locker (used by paho packets.ControlPacket.WriteTo).
// On a write timeout it closes the underlying connection so partial frames cannot corrupt
// MQTT framing and autopaho reconnects immediately.
type writeDeadlineConn struct {
	net.Conn
	sync.Mutex
	writeTimeout time.Duration
}

var _ sync.Locker = (*writeDeadlineConn)(nil)

// Write sets a write deadline before delegating to the underlying connection and clears it afterwards.
// If the write times out, the underlying connection is closed to prevent partial-frame corruption.
func (c *writeDeadlineConn) Write(b []byte) (int, error) {
	if c.writeTimeout > 0 {
		if err := c.Conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
			return 0, err
		}

		defer func() { _ = c.Conn.SetWriteDeadline(time.Time{}) }()
	}

	n, err := c.Conn.Write(b)
	if err != nil && isTimeoutError(err) {
		_ = c.Conn.Close()
	}

	return n, err
}

func isTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}

	return false
}
