package mqttv5

import (
	"context"
	"fmt"

	"github.com/eclipse/paho.golang/paho"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

func (c *Client) lockSubscriptions(ctx context.Context) error {
	select {
	case c.subOps <- struct{}{}:
		if err := ctx.Err(); err != nil {
			c.unlockSubscriptions()

			return err
		}

		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) unlockSubscriptions() { <-c.subOps }

// Subscribe subscribes to a single topic filter.
func (c *Client) Subscribe(ctx context.Context, topic string, qos byte, cb transport.MessageHandler) error {
	return c.SubscribeMultiple(ctx, map[string]byte{topic: qos}, cb)
}

// SubscribeMultiple registers routes before sending the filters, even before Connect,
// so the handlers can receive messages already queued for a resumed session.
func (c *Client) SubscribeMultiple(ctx context.Context, filters map[string]byte, cb transport.MessageHandler) error {
	ctx, cancel := context.WithTimeout(ctx, c.opTimeout())
	defer cancel()

	if err := c.lockSubscriptions(ctx); err != nil {
		return err
	}
	defer c.unlockSubscriptions()

	c.mu.Lock()
	m, session := c.manager, c.session
	pending := m == nil || !m.initialized()

	if c.closed || (!pending && m.ctx.Err() != nil) {
		c.mu.Unlock()

		return ErrNotStarted
	}

	old := make(map[string]subscription, len(filters))
	topics := make([]string, 0, len(filters))
	subs := make([]paho.SubscribeOptions, 0, len(filters))

	for topic, qos := range filters {
		if s, ok := c.subs[topic]; ok {
			old[topic] = s
		}

		c.subs[topic] = subscription{qos: qos, cb: cb}

		topics = append(topics, topic)
		subs = append(subs, paho.SubscribeOptions{Topic: topic, QoS: qos})
	}
	c.mu.Unlock()

	if pending || len(subs) == 0 {
		return nil
	}

	var reasons []byte

	resp, err := m.cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs})
	if resp != nil {
		reasons = resp.Reasons
	}

	err = subscriptionAck("subscribe", topics, reasons, err)
	c.recordSubscribe(topics, old, session, err)

	return err
}

func (c *Client) recordSubscribe(topics []string, old map[string]subscription, session uint64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, topic := range topics {
		switch {
		case transport.SubscriptionApplied(err, topic):
			s := c.subs[topic]
			s.confirmedSession = session
			c.subs[topic] = s
		default:
			if previous, ok := old[topic]; ok {
				c.subs[topic] = previous
			} else {
				delete(c.subs, topic)
			}
		}
	}
}

// Unsubscribe removes the subscriptions for the topic filters.
func (c *Client) Unsubscribe(ctx context.Context, topics ...string) error {
	ctx, cancel := context.WithTimeout(ctx, c.opTimeout())
	defer cancel()

	if err := c.lockSubscriptions(ctx); err != nil {
		return err
	}
	defer c.unlockSubscriptions()

	cm, err := c.getConnectionManager(ctx)
	if err != nil || len(topics) == 0 {
		return err
	}

	var reasons []byte

	resp, err := cm.Unsubscribe(ctx, &paho.Unsubscribe{Topics: topics})
	if resp != nil {
		reasons = resp.Reasons
	}

	err = subscriptionAck("unsubscribe", topics, reasons, err)

	c.mu.Lock()
	for _, topic := range topics {
		if transport.SubscriptionApplied(err, topic) {
			delete(c.subs, topic)
		}
	}
	c.mu.Unlock()

	return err
}

// resubscribe restores pending filters without resending filters confirmed in a retained session.
func (c *Client) resubscribe(m *connectionManager, connection uint64, sessionPresent bool) {
	ctx, cancel := context.WithTimeout(context.Background(), c.opTimeout())
	defer cancel()

	if err := c.lockSubscriptions(ctx); err != nil {
		c.errs.Printf("courier: could not restore subscriptions: %v", err)

		return
	}
	defer c.unlockSubscriptions()

	session, subs := c.pendingSubscriptions(m, connection, sessionPresent)
	if len(subs) == 0 {
		return
	}

	resp, err := m.cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs})
	if resp != nil && len(resp.Reasons) == len(subs) {
		c.mu.Lock()
		for i, sub := range subs {
			if resp.Reasons[i] < reasonFailure {
				s := c.subs[sub.Topic]
				s.confirmedSession = session
				c.subs[sub.Topic] = s
			}
		}
		c.mu.Unlock()
	}

	logResubscribeFailures(c.errs, subs, resp, err)
}

func (c *Client) pendingSubscriptions(
	m *connectionManager, connection uint64, sessionPresent bool,
) (uint64, []paho.SubscribeOptions) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.manager != m || c.connection != connection || !c.up.Load() {
		return 0, nil
	}

	// A new session needs a full replay. A resumed session often has no pending filters.
	capacity := 0
	if !sessionPresent {
		capacity = len(c.subs)
	}

	subs := make([]paho.SubscribeOptions, 0, capacity)

	for topic, s := range c.subs {
		if s.confirmedSession == c.session {
			continue
		}

		sub := paho.SubscribeOptions{Topic: topic, QoS: s.qos}
		if sessionPresent {
			// A new adapter can't query which filters the broker kept.
			// Deliver retained messages for new filters only.
			sub.RetainHandling = 1
		}

		subs = append(subs, sub)
	}

	return c.session, subs
}

type partialSubscriptionError struct {
	err     error
	applied map[string]struct{}
}

func (e *partialSubscriptionError) Error() string { return e.err.Error() }
func (e *partialSubscriptionError) Unwrap() error { return e.err }

func (e *partialSubscriptionError) Applied(topic string) bool {
	_, ok := e.applied[topic]

	return ok
}

func subscriptionAck(op string, topics []string, reasons []byte, err error) error {
	if len(reasons) != len(topics) {
		if err != nil {
			return err
		}

		return fmt.Errorf("courier: %s returned %d reason codes for %d filters", op, len(reasons), len(topics))
	}

	if err == nil {
		err = firstFailure(op, reasons)
	}

	if err == nil {
		return nil
	}

	applied := make(map[string]struct{})

	for i, code := range reasons {
		if code < reasonFailure {
			applied[topics[i]] = struct{}{}
		}
	}

	if len(applied) != 0 {
		return &partialSubscriptionError{err: err, applied: applied}
	}

	return err
}
