package otelcourier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/gojek/courier-go"
)

type traceparent int

const traceparentKey traceparent = 0

func TestSubscribeTraceSpan(t *testing.T) {
	tp := trace.NewTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp.RegisterSpanProcessor(sr)

	reg := prom.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(reg))
	require.NoError(t, err)
	mp := metric.NewMeterProvider(metric.WithReader(exporter))

	mwf := New("test-service", WithTracerProvider(tp), WithMeterProvider(mp))
	uErr := errors.New("error_from_upstream")

	u := mwf.SubscriberMiddleware(courier.NewSubscriberFuncs(
		func(_ context.Context, _ string, _ courier.MessageHandler, _ ...courier.Option) error {
			return uErr
		},
		func(_ context.Context, _ map[string]courier.QOSLevel, _ courier.MessageHandler) error {
			return nil
		},
	))

	assert.EqualError(t, u.Subscribe(context.Background(), "test-topic",
		func(_ context.Context, _ courier.PubSub, _ *courier.Message) {},
		courier.QOSOne,
	), uErr.Error())

	spans := sr.Ended()
	require.Len(t, spans, 1)

	span := spans[0]

	t.Run("Attributes", func(t *testing.T) {
		assert.Equal(t, subscribeSpanName, span.Name())
		assert.Equal(t, oteltrace.SpanKindClient, span.SpanKind())

		got := attribute.NewSet(span.Attributes()...)
		expected := attribute.NewSet([]attribute.KeyValue{
			semconv.ServiceNameKey.String("test-service"),
			MQTTTopic.String("test-topic"),
			MQTTQoS.Int(1),
		}...)

		assert.Equal(t, expected, got)
	})

	t.Run("Events", func(t *testing.T) {
		got := attribute.NewSet(span.Events()[0].Attributes...)
		expected := attribute.NewSet([]attribute.KeyValue{
			semconv.ExceptionMessageKey.String(uErr.Error()),
			semconv.ExceptionTypeKey.String(reflect.TypeOf(uErr).String()),
		}...)

		assert.Equal(t, expected, got)
		assert.Equal(t, codes.Error, span.Status().Code)
		assert.Equal(t, subscribeErrMessage, span.Status().Description)
	})

	t.Run("Metrics", func(t *testing.T) {
		vsn := courier.Version()
		buf := bytes.NewBufferString(fmt.Sprintf(`# HELP courier_subscribe_attempts_total Number of subscribe attempts
# TYPE courier_subscribe_attempts_total counter
courier_subscribe_attempts_total{mqtt_qos="1",mqtt_topic="test-topic",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
# HELP courier_subscribe_failures_total Number of subscribe failures
# TYPE courier_subscribe_failures_total counter
courier_subscribe_failures_total{mqtt_qos="1",mqtt_topic="test-topic",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
`, vsn, vsn))
		assert.NoError(t, testutil.GatherAndCompare(reg, buf,
			"courier_subscribe_attempts_total",
			"courier_subscribe_failures_total",
		))

		metrics, err := reg.Gather()
		assert.NoError(t, err)

		var found bool
		for _, metricFamily := range metrics {
			if metricFamily.GetName() != "courier_subscribe_latency_seconds" {
				continue
			}
			found = true

			for _, m := range metricFamily.GetMetric() {
				assert.EqualValues(t, 1, m.GetHistogram().GetSampleCount())
			}
		}

		assert.True(t, found)
	})
}

func TestSubscribeMultipleTraceSpan(t *testing.T) {
	tp := trace.NewTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp.RegisterSpanProcessor(sr)

	reg := prom.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(reg))
	require.NoError(t, err)
	mp := metric.NewMeterProvider(metric.WithReader(exporter))

	mwf := New("test-service", WithTracerProvider(tp), WithMeterProvider(mp))
	uErr := errors.New("error_from_upstream")

	u := mwf.SubscriberMiddleware(courier.NewSubscriberFuncs(
		func(_ context.Context, _ string, _ courier.MessageHandler, _ ...courier.Option) error {
			return nil
		},
		func(_ context.Context, _ map[string]courier.QOSLevel, _ courier.MessageHandler) error {
			return uErr
		},
	))

	assert.EqualError(t, u.SubscribeMultiple(context.Background(), map[string]courier.QOSLevel{
		"test-topic-1": courier.QOSOne,
		"test-topic-2": courier.QOSTwo,
	}, func(_ context.Context, _ courier.PubSub, _ *courier.Message) {}), uErr.Error())

	spans := sr.Ended()
	require.Len(t, spans, 1)

	span := spans[0]

	t.Run("Attributes", func(t *testing.T) {
		got := attribute.NewSet(span.Attributes()...)
		expected := attribute.NewSet([]attribute.KeyValue{
			semconv.ServiceNameKey.String("test-service"),
			MQTTTopicWithQoS.StringSlice([]string{
				"test-topic-1 | qos[1]",
				"test-topic-2 | qos[2]",
			}),
		}...)

		assert.Equal(t, expected, got)
		assert.Equal(t, subscribeMultipleSpanName, span.Name())
		assert.Equal(t, oteltrace.SpanKindClient, span.SpanKind())
	})

	t.Run("Events", func(t *testing.T) {
		got := attribute.NewSet(span.Events()[0].Attributes...)
		expected := attribute.NewSet([]attribute.KeyValue{
			semconv.ExceptionMessageKey.String(uErr.Error()),
			semconv.ExceptionTypeKey.String(reflect.TypeOf(uErr).String()),
		}...)

		assert.Equal(t, expected, got)
		assert.Equal(t, codes.Error, span.Status().Code)
		assert.Equal(t, subscribeMultipleErrMessage, span.Status().Description)
	})

	t.Run("Metrics", func(t *testing.T) {
		vsn := courier.Version()
		buf := bytes.NewBufferString(fmt.Sprintf(`# HELP courier_subscribe_attempts_total Number of subscribe attempts
# TYPE courier_subscribe_attempts_total counter
courier_subscribe_attempts_total{mqtt_qos="1",mqtt_topic="test-topic-1",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
courier_subscribe_attempts_total{mqtt_qos="2",mqtt_topic="test-topic-2",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
# HELP courier_subscribe_failures_total Number of subscribe failures
# TYPE courier_subscribe_failures_total counter
courier_subscribe_failures_total{mqtt_qos="1",mqtt_topic="test-topic-1",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
courier_subscribe_failures_total{mqtt_qos="2",mqtt_topic="test-topic-2",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
`, vsn, vsn, vsn, vsn))
		assert.NoError(t, testutil.GatherAndCompare(reg, buf,
			"courier_subscribe_attempts_total",
			"courier_subscribe_failures_total",
		))

		metrics, err := reg.Gather()
		assert.NoError(t, err)

		var found bool
		for _, metricFamily := range metrics {
			if metricFamily.GetName() != "courier_subscribe_latency_seconds" {
				continue
			}
			found = true

			for _, m := range metricFamily.GetMetric() {
				assert.EqualValues(t, 1, m.GetHistogram().GetSampleCount())

				for _, labelPair := range m.GetLabel() {
					assert.NotEqual(t,
						strings.ReplaceAll(string(MQTTTopicWithQoS), ".", "_"),
						labelPair.GetName(),
					)
				}
			}
		}

		assert.True(t, found)
	})
}

func TestSubscriberSpanNotInstrumented(t *testing.T) {
	u := courier.UnsubscriberFunc(func(ctx context.Context, _ ...string) error {
		span := oteltrace.SpanFromContext(ctx)
		ok := !span.SpanContext().IsValid()
		assert.True(t, ok)
		return nil
	})

	err := u.Unsubscribe(context.Background(), "test-topic-1", "test-topic-2")
	assert.NoError(t, err)
}

func Test_instrumentCallback(t *testing.T) {
	tp := trace.NewTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp.RegisterSpanProcessor(sr)

	reg := prom.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(reg))
	require.NoError(t, err)
	mp := metric.NewMeterProvider(metric.WithReader(exporter))

	extFn := func(ctx context.Context) propagation.TextMapCarrier {
		return ctx.Value(traceparentKey).(propagation.TextMapCarrier)
	}

	m := New("test-service",
		WithTracerProvider(tp),
		WithMeterProvider(mp),
		WithTextMapPropagator(propagation.NewCompositeTextMapPropagator(&propagation.TraceContext{})),
		WithTextMapCarrierExtractFunc(extFn),
	)

	callback := m.instrumentCallback(func(ctx context.Context, _ courier.PubSub, _ *courier.Message) {
		span := oteltrace.SpanFromContext(ctx)

		span.SetAttributes(attribute.String("test-attr", "test-value"))
		span.RecordError(errors.New("test-error"))
		span.SetStatus(codes.Error, "test-error-msg")
	})

	c, _ := courier.NewClient()
	callback(context.WithValue(context.Background(), traceparentKey, &propagation.MapCarrier{
		"traceparent": "00-c8e801456e8232f618c49c6f65f101db-1986c136102242cd-01",
	}), c, &courier.Message{
		Topic:    "test-topic",
		QoS:      courier.QOSOne,
		Retained: true,
		UserProperties: map[string]string{
			"traceparent": "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
		},
	})

	spans := sr.Ended()
	require.Len(t, spans, 1)
	span := spans[0]

	t.Run("Span", func(t *testing.T) {
		assert.Equal(t, "c8e801456e8232f618c49c6f65f101db", span.SpanContext().TraceID().String())
		assert.Equal(t, "1986c136102242cd", span.Parent().SpanID().String(), "the legacy parent wins over native User Properties")
		assert.Equal(t, "Test_instrumentCallback.func2", span.Name())
	})

	t.Run("Attributes", func(t *testing.T) {
		got := attribute.NewSet(span.Attributes()...)
		expected := attribute.NewSet([]attribute.KeyValue{
			MQTTTopic.String("test-topic"),
			MQTTQoS.Int(int(courier.QOSOne)),
			MQTTRetained.Bool(true),
			semconv.ServiceNameKey.String("test-service"),
			semconv.CodeFunction("Test_instrumentCallback.func2"),
			semconv.CodeNamespace("github.com/gojek/courier-go/otelcourier"),
			attribute.String("test-attr", "test-value"),
		}...)

		assert.Equal(t, expected, got)
	})

	t.Run("Events", func(t *testing.T) {
		got := attribute.NewSet(span.Events()[0].Attributes...)
		expected := attribute.NewSet([]attribute.KeyValue{
			semconv.ExceptionMessageKey.String("test-error"),
			semconv.ExceptionTypeKey.String(reflect.TypeOf(errors.New("test-error")).String()),
		}...)

		assert.Equal(t, expected, got)
		assert.Equal(t, codes.Error, span.Status().Code)
		assert.Equal(t, "test-error-msg", span.Status().Description)
	})

	t.Run("Metrics", func(t *testing.T) {
		vsn := courier.Version()
		buf := bytes.NewBufferString(fmt.Sprintf(`# HELP courier_subscribe_callback_attempts_total Number of subscribe.callback attempts
# TYPE courier_subscribe_callback_attempts_total counter
courier_subscribe_callback_attempts_total{code_function="Test_instrumentCallback.func2",code_namespace="github.com/gojek/courier-go/otelcourier",mqtt_qos="1",mqtt_retained="true",mqtt_topic="test-topic",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
# HELP courier_subscribe_callback_failures_total Number of subscribe.callback failures
# TYPE courier_subscribe_callback_failures_total counter
courier_subscribe_callback_failures_total{code_function="Test_instrumentCallback.func2",code_namespace="github.com/gojek/courier-go/otelcourier",mqtt_qos="1",mqtt_retained="true",mqtt_topic="test-topic",otel_scope_name="github.com/gojek/courier-go/otelcourier",otel_scope_version="semver:%s",service_name="test-service"} 1
`, vsn, vsn))

		assert.NoError(t, testutil.GatherAndCompare(reg, buf,
			"courier_subscribe_callback_attempts_total",
			"courier_subscribe_callback_failures_total",
		))
	})
}

func Test_instrumentCallbackDisabled(t *testing.T) {
	tp := trace.NewTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp.RegisterSpanProcessor(sr)

	m := New("test-service", WithTracerProvider(tp), DisableCallbackTracing)

	callback := m.instrumentCallback(func(_ context.Context, _ courier.PubSub, _ *courier.Message) {})

	c, _ := courier.NewClient()
	callback(context.Background(), c, &courier.Message{})

	spans := sr.Ended()
	require.Len(t, spans, 0)
}

func Test_instrumentCallbackExtractsUserProperties(t *testing.T) {
	tp := trace.NewTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp.RegisterSpanProcessor(sr)

	m := New("test-service",
		WithTracerProvider(tp),
		WithMeterProvider(metric.NewMeterProvider()),
		WithTextMapPropagator(propagation.NewCompositeTextMapPropagator(&propagation.TraceContext{})),
	)

	callback := m.instrumentCallback(func(context.Context, courier.PubSub, *courier.Message) {})

	c, _ := courier.NewClient()
	callback(context.Background(), c, &courier.Message{
		Topic: "test-topic",
		UserProperties: map[string]string{
			"traceparent": "00-c8e801456e8232f618c49c6f65f101db-1986c136102242cd-01",
		},
	})

	spans := sr.Ended()
	require.Len(t, spans, 1)
	assert.Equal(t, "c8e801456e8232f618c49c6f65f101db", spans[0].SpanContext().TraceID().String())
	assert.Equal(t, "1986c136102242cd", spans[0].Parent().SpanID().String())
}

func TestMQTTv5TracePropagation(t *testing.T) {
	topic := fmt.Sprintf("otel-native-%d", time.Now().UnixNano())
	c, err := courier.NewClient(append(defOpts[:len(defOpts):len(defOpts)],
		courier.WithClientID(topic), courier.WithMQTTVersion(courier.MQTTv5))...)
	require.NoError(t, err)

	sr := tracetest.NewSpanRecorder()
	tp := trace.NewTracerProvider(trace.WithSpanProcessor(sr))
	propagator := propagation.TraceContext{}
	m := New("test-service", WithTracerProvider(tp), WithTextMapPropagator(propagator))
	c.UsePublisherMiddleware(m.PublisherMiddleware)
	c.UseSubscriberMiddleware(m.SubscriberMiddleware)
	require.NoError(t, c.Start())
	t.Cleanup(c.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type delivery struct {
		msg   *courier.Message
		trace oteltrace.SpanContext
	}

	got := make(chan delivery, 1)
	require.NoError(t, c.Subscribe(ctx, topic, func(ctx context.Context, _ courier.PubSub, msg *courier.Message) {
		got <- delivery{msg, oteltrace.SpanContextFromContext(ctx)}
	}, courier.QOSOne))

	const payload = `{"data":"original"}`
	require.NoError(t, c.Publish(ctx, topic, json.RawMessage(payload), courier.QOSOne))

	var received delivery
	select {
	case received = <-got:
	case <-ctx.Done():
		t.Fatal("waiting for MQTT v5 delivery:", ctx.Err())
	}

	assert.Equal(t, courier.QOSOne, received.msg.QoS)
	var body json.RawMessage
	require.NoError(t, received.msg.DecodePayload(&body))
	assert.Equal(t, payload, string(body))

	var published oteltrace.SpanContext
	for _, span := range sr.Ended() {
		if span.Name() == publishSpanName {
			published = span.SpanContext()
		}
	}

	require.True(t, published.IsValid())
	wire := propagator.Extract(context.Background(), propagation.MapCarrier(received.msg.UserProperties))
	wireParent := oteltrace.SpanContextFromContext(wire)
	assert.Equal(t, published.SpanID(), wireParent.SpanID())
	assert.Equal(t, published.TraceID(), wireParent.TraceID())
	assert.Equal(t, published.TraceID(), received.trace.TraceID())
	assert.NotEqual(t, published.SpanID(), received.trace.SpanID())
}
