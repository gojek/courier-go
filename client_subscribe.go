package courier

import (
	"bytes"
	"context"

	"github.com/gojek/courier-go/internal/mqtt/transport"
	"github.com/gojekfarm/xtools/generic/slice"
)

// Subscribe allows to subscribe to messages from an MQTT broker.
//
// With an address-based MQTT v5 client, Subscribe may be called before Start.
// The handler is registered immediately to receive queued messages on session resume.
// Pending filters are sent to the broker after it connects.
func (c *Client) Subscribe(ctx context.Context, topic string, callback MessageHandler, opts ...Option) error {
	ctx, results := c.captureSubscriptionResults(ctx)

	err := c.subscriber.Subscribe(ctx, topic, callback, opts...)
	if err != nil && results.outcome(topic)&subscriptionApplied == 0 {
		return err
	}

	c.subMu.Lock()
	c.subscriptions[topic] = &subscriptionMeta{
		topic:    topic,
		options:  opts,
		callback: callback,
	}
	c.subMu.Unlock()

	return err
}

// SubscribeMultiple allows to subscribe to messages on multiple topics from an MQTT broker.
// See Subscribe for calling it on MQTT v5 before Start.
func (c *Client) SubscribeMultiple(
	ctx context.Context,
	topicsWithQos map[string]QOSLevel,
	callback MessageHandler,
) error {
	ctx, results := c.captureSubscriptionResults(ctx)

	err := c.subscriber.SubscribeMultiple(ctx, topicsWithQos, callback)
	if err != nil && results == nil {
		return err
	}

	c.subMu.Lock()

	for topic, qos := range topicsWithQos {
		if err != nil && results.outcome(topic)&subscriptionApplied == 0 {
			continue
		}

		c.subscriptions[topic] = &subscriptionMeta{
			topic:    topic,
			options:  []Option{qos},
			callback: callback,
		}
	}

	c.subMu.Unlock()

	return err
}

// UseSubscriberMiddleware appends a SubscriberMiddlewareFunc to the chain.
// Middleware can be used to intercept or otherwise modify, process or skip subscriptions.
// They are executed in the order that they are applied to the Client.
func (c *Client) UseSubscriberMiddleware(mwf ...SubscriberMiddlewareFunc) {
	for _, fn := range mwf {
		c.sMiddlewares = append(c.sMiddlewares, fn)
	}

	c.subscriber = subscriberFuncs(c)

	for i := len(c.sMiddlewares) - 1; i >= 0; i-- {
		c.subscriber = c.sMiddlewares[i].Middleware(c.subscriber)
	}
}

type subscriptionMeta struct {
	topic    string
	options  []Option
	callback MessageHandler
}

func subscriberFuncs(c *Client) Subscriber {
	return NewSubscriberFuncs(
		func(ctx context.Context, topic string, callback MessageHandler, opts ...Option) error {
			o := composeOptions(opts)

			var eo execOpt = execOneRandom
			if c.options.sharedSubscriptionPredicate(topic) {
				eo = subscribeOnlyOnce(topic)
			}

			return c.execute(ctx, func(cc *brokerConnection) error {
				err := cc.Subscribe(ctx, topic, o.qos, callbackWrapper(c, cc.info.ClientID, callback))
				recordSubscriptionResult(ctx, topic, err)

				return operationError(ctx, err, ErrSubscribeTimeout)
			}, eo)
		},
		func(ctx context.Context, topicsWithQos map[string]QOSLevel, callback MessageHandler) error {
			sharedSubs, normalSubs := filterSubs(topicsWithQos, c.options.sharedSubscriptionPredicate)

			execs := make([]func() error, 0, 2)

			if len(sharedSubs) > 0 {
				execs = append(execs, func() error {
					return c.execute(ctx, func(cc *brokerConnection) error {
						return c.subscribeMultipleOn(ctx, cc, sharedSubs, callback)
					}, execAll)
				})
			}

			if len(normalSubs) > 0 {
				execs = append(execs, func() error {
					return c.execute(ctx, func(cc *brokerConnection) error {
						return c.subscribeMultipleOn(ctx, cc, normalSubs, callback)
					}, execOneRandom)
				})
			}

			// Collect each driver's outcome, even on cancellation, before updating subscription state.
			return slice.Reduce(slice.MapConcurrent(execs, func(f func() error) error { return f() }), accumulateErrors)
		},
	)
}

func (c *Client) subscribeMultipleOn(
	ctx context.Context, cc *brokerConnection, filters map[string]byte, callback MessageHandler,
) error {
	err := cc.SubscribeMultiple(ctx, filters, callbackWrapper(c, cc.info.ClientID, callback))
	for topic := range filters {
		recordSubscriptionResult(ctx, topic, err)
	}

	return operationError(ctx, err, ErrSubscribeMultipleTimeout)
}

func callbackWrapper(c *Client, clientID string, callback MessageHandler) transport.MessageHandler {
	return func(m transport.Delivery) {
		ctx := withClientID(context.Background(), clientID)

		msg := NewMessageWithDecoderAndAck(
			c.options.newDecoder(ctx, bytes.NewReader(m.Payload)), m.Ack,
		)
		msg.ID = int(m.PacketID)
		msg.Topic = m.Topic
		msg.Duplicate = m.Duplicate
		msg.Retained = m.Retained
		msg.QoS = QOSLevel(m.QoS)

		if p := m.Properties; p != nil {
			msg.UserProperties = p.UserProperties
			msg.ContentType = p.ContentType
			msg.ResponseTopic = p.ResponseTopic
			msg.CorrelationData = p.CorrelationData
		}

		callback(ctx, c, msg)
	}
}

func subscribeOnlyOnce(topic string) execOptWithState {
	return func(f func(*brokerConnection) error, s *internalState) error {
		s.mu.Lock()
		defer s.mu.Unlock()

		if s.subsCalled.Has(topic) {
			return nil
		}

		err := f(s.client)
		if err == nil {
			s.subsCalled.Add(topic)
		}

		return err
	}
}

func filterSubs(
	topicsWithQos map[string]QOSLevel,
	predicate SharedSubscriptionPredicate,
) (map[string]byte, map[string]byte) {
	sharedSubs, normalSubs := make(map[string]byte), make(map[string]byte)

	for topic, qosLevel := range topicsWithQos {
		if predicate(topic) {
			sharedSubs[topic] = byte(qosLevel)

			continue
		}

		normalSubs[topic] = byte(qosLevel)
	}

	return sharedSubs, normalSubs
}

func routeFilters(topicsWithQos map[string]QOSLevel) map[string]byte {
	m := make(map[string]byte)

	for topic, q := range topicsWithQos {
		m[topic] = byte(q)
	}

	return m
}
