package mqttv5

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/eclipse/paho.golang/paho/log"
	"log/slog"

	mqtt "github.com/gojek/paho.mqtt.golang"
)

// LogLevel controls MQTT v5 Paho logging verbosity.
type LogLevel int

const (
	LogLevelDefault LogLevel = iota
	LogLevelDebug
	LogLevelWarn
	LogLevelError
)

func (l LogLevel) paho() mqtt.LogLevel {
	switch l {
	case LogLevelDebug:
		return mqtt.LogLevelDebug
	case LogLevelWarn:
		return mqtt.LogLevelWarn
	case LogLevelError:
		return mqtt.LogLevelError
	default:
		return mqtt.LogLevelDefault
	}
}

// slogPrinter adapts a slog.Logger to the paho.golang log.Logger interface.
type slogPrinter struct {
	l     *slog.Logger
	level slog.Level
}

func (s slogPrinter) Println(v ...interface{}) {
	s.l.Log(context.Background(), s.level, strings.TrimSpace(fmt.Sprintln(v...)))
}

func (s slogPrinter) Printf(format string, v ...interface{}) {
	s.l.Log(context.Background(), s.level, strings.TrimSpace(fmt.Sprintf(format, v...)))
}

// pahoLoggers returns the debug and error loggers for the v5 library.
// The v5 library has no separate warning sink; Warn and Error both log errors only.
func pahoLoggers(level LogLevel, clientID string, out io.Writer) (debug, errs log.Logger) {
	if level.paho() == mqtt.LogLevelDefault {
		return log.NOOPLogger{}, log.NOOPLogger{}
	}

	h := slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})).
		With(slog.String("clientID", clientID))
	errs = slogPrinter{l: h, level: slog.LevelError}

	if level.paho() == mqtt.LogLevelDebug {
		return slogPrinter{l: h, level: slog.LevelDebug}, errs
	}

	return log.NOOPLogger{}, errs
}