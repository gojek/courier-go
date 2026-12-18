package mqttv5

import (
	"errors"
	"testing"

	"github.com/eclipse/paho.golang/paho"
	"github.com/eclipse/paho.golang/paho/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogResubscribeFailures(t *testing.T) {
	subs := []paho.SubscribeOptions{{Topic: "a"}, {Topic: "b"}, {Topic: "c"}}

	t.Run("a failed call is reported once", func(t *testing.T) {
		p := &capturePrinter{}
		logResubscribeFailures(p, subs, nil, errors.New("connection down"))

		require.Len(t, p.lines, 1)
		assert.Contains(t, p.lines[0], "3 filter(s)")
		assert.Contains(t, p.lines[0], "connection down")
	})

	t.Run("each rejected topic is named", func(t *testing.T) {
		p := &capturePrinter{}
		logResubscribeFailures(p, subs, &paho.Suback{Reasons: []byte{1, 0x87, 1}}, nil)

		require.Len(t, p.lines, 1)
		assert.Contains(t, p.lines[0], `"b"`)
		assert.Contains(t, p.lines[0], "0x87")
	})

	t.Run("a granted resubscribe logs nothing", func(t *testing.T) {
		p := &capturePrinter{}
		logResubscribeFailures(p, subs, &paho.Suback{Reasons: []byte{0, 1, 2}}, nil)

		assert.Empty(t, p.lines)
	})
}

func TestPahoLoggers(t *testing.T) {
	for level, want := range map[LogLevel][2]bool{ // {debug is real, errors is real}
		LogLevelDefault: {false, false},
		LogLevelDebug:   {true, true},
		LogLevelWarn:    {false, true},
		LogLevelError:   {false, true},
	} {
		debug, errs := pahoLoggers(level, "id", &discardWriter{})

		_, debugNoop := debug.(log.NOOPLogger)
		_, errsNoop := errs.(log.NOOPLogger)

		assert.Equal(t, want, [2]bool{!debugNoop, !errsNoop}, "level %v", level)
	}
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
