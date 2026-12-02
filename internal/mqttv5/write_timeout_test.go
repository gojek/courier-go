package mqttv5

import (
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type spyConn struct {
	net.Conn
	mu           sync.Mutex
	deadlines    []time.Time
	setErr       error
	writeErr     error
	closed       atomic.Bool
	writePayload []byte
}

func (s *spyConn) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	s.deadlines = append(s.deadlines, t)
	err := s.setErr
	s.mu.Unlock()

	return err
}

func (s *spyConn) Write(b []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}

	s.mu.Lock()
	s.writePayload = append(s.writePayload, b...)
	s.mu.Unlock()

	return len(b), nil
}

func (s *spyConn) Close() error {
	s.closed.Store(true)

	return nil
}

func TestWriteDeadlineConn_SetsAndClearsDeadline(t *testing.T) {
	spy := &spyConn{}
	wc := &writeDeadlineConn{Conn: spy, writeTimeout: 200 * time.Millisecond}

	n, err := wc.Write([]byte("hello"))
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	assert.Equal(t, []byte("hello"), spy.writePayload)
	assert.False(t, spy.closed.Load())

	require.Len(t, spy.deadlines, 2)
	assert.False(t, spy.deadlines[0].IsZero(), "deadline must be set before write")
	assert.True(t, spy.deadlines[1].IsZero(), "deadline must be cleared after write")
}

func TestWriteDeadlineConn_ZeroTimeoutSkipsDeadline(t *testing.T) {
	spy := &spyConn{}
	wc := &writeDeadlineConn{Conn: spy, writeTimeout: 0}

	n, err := wc.Write([]byte("hi"))
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Empty(t, spy.deadlines)
}

func TestWriteDeadlineConn_PropagatesSetDeadlineError(t *testing.T) {
	wantErr := errors.New("deadline failed")
	spy := &spyConn{setErr: wantErr}
	wc := &writeDeadlineConn{Conn: spy, writeTimeout: time.Second}

	n, err := wc.Write([]byte("hi"))
	assert.Zero(t, n)
	assert.ErrorIs(t, err, wantErr)
	assert.Empty(t, spy.writePayload)
}

func TestWriteDeadlineConn_ClosesConnOnTimeout(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	wc := &writeDeadlineConn{
		Conn:         clientConn,
		writeTimeout: 50 * time.Millisecond,
	}

	// Nobody reads from serverConn, so net.Pipe().Write blocks until the write deadline expires.
	_, err := wc.Write([]byte("blocked"))
	require.Error(t, err)
	assert.True(t, isTimeoutError(err))

	// The underlying connection must now be closed so readers unblock immediately.
	buf := make([]byte, 1)
	_, readErr := serverConn.Read(buf)
	assert.ErrorIs(t, readErr, io.EOF)
}

func TestWriteDeadlineConn_ConcurrentPacketWrites(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer func() { _ = clientConn.Close() }()
	defer func() { _ = serverConn.Close() }()

	wc := &writeDeadlineConn{
		Conn:         clientConn,
		writeTimeout: time.Second,
	}

	const count = 10
	readErrs := make(chan error, 1)

	go func() {
		for i := 0; i < count; i++ {
			pkt, err := packets.ReadPacket(serverConn)
			if err != nil {
				readErrs <- err

				return
			}

			if pkt.Type != packets.PUBLISH {
				readErrs <- errors.New("unexpected packet type")

				return
			}
		}

		readErrs <- nil
	}()

	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			pub := &packets.Publish{Topic: "test/topic", Payload: []byte("payload")}
			_, err := pub.WriteTo(wc)
			assert.NoError(t, err)
		}()
	}

	wg.Wait()
	require.NoError(t, <-readErrs)
}
