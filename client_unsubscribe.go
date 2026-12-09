package courier

import (
	"context"

	"github.com/gojek/courier-go/internal/mqttv5"
	mqtt "github.com/gojek/paho.mqtt.golang"
)

// Unsubscribe removes any subscription to messages from an MQTT broker
func (c *Client) Unsubscribe(ctx context.Context, topics ...string) error {
	ctx, results := c.captureSubscriptionResults(ctx)

	err := c.unsubscriber.Unsubscribe(ctx, topics...)
	if err != nil && results == nil {
		return err
	}

	c.subMu.Lock()
	for _, topic := range topics {
		// In multi-connection mode, keep filters for which any connection failed.
		if err == nil || results.outcome(topic) == subscriptionApplied {
			delete(c.subscriptions, topic)
		}
	}
	c.subMu.Unlock()

	return err
}

// UseUnsubscriberMiddleware appends a UnsubscriberMiddlewareFunc to the chain.
// Middleware can be used to intercept or otherwise modify, process or skip subscriptions.
// They are executed in the order that they are applied to the Client.
func (c *Client) UseUnsubscriberMiddleware(mwf ...UnsubscriberMiddlewareFunc) {
	for _, fn := range mwf {
		c.usMiddlewares = append(c.usMiddlewares, fn)
	}

	c.unsubscriber = unsubscriberHandler(c)

	for i := len(c.usMiddlewares) - 1; i >= 0; i-- {
		c.unsubscriber = c.usMiddlewares[i].Middleware(c.unsubscriber)
	}
}

func unsubscriberHandler(c *Client) Unsubscriber {
	return UnsubscriberFunc(func(ctx context.Context, topics ...string) error {
		return c.execute(ctx, func(cc mqtt.Client) error {
			err := c.handleToken(ctx, cc.Unsubscribe(topics...), ErrUnsubscribeTimeout)
			for _, topic := range topics {
				recordSubscriptionResult(ctx, topic, err)
			}

			return err
		}, removeSubsFromState(topics...))
	})
}

func removeSubsFromState(topics ...string) execOptWithState {
	return func(f func(mqtt.Client) error, s *internalState) error {
		s.mu.Lock()
		defer s.mu.Unlock()

		err := f(s.client)
		for _, topic := range topics {
			if mqttv5.SubscriptionApplied(err, topic) {
				s.subsCalled.Delete(topic)
			}
		}

		return err
	}
}
