package mqttv5

import (
	"context"
	"errors"
	"fmt"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"

	mqtt "github.com/gojek/paho.mqtt.golang"
)

func (v *Client) lockSubscriptions(ctx context.Context) error {
	select {
	case v.subOps <- struct{}{}:
		if err := ctx.Err(); err != nil {
			v.unlockSubscriptions()

			return err
		}

		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (v *Client) unlockSubscriptions() { <-v.subOps }

func (v *Client) subscribe(ctx context.Context, filters map[string]byte, cb mqtt.MessageHandler) mqtt.Token {
	ctx, cancel := context.WithTimeout(ctx, v.opTimeout())
	defer cancel()

	if err := v.lockSubscriptions(ctx); err != nil {
		return completed(err)
	}
	defer v.unlockSubscriptions()

	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()

		return completed(ErrNotStarted)
	}

	cm, session := v.cm, v.session
	pending := cm == nil || !v.connectToken.finished()
	old := make(map[string]subscription, len(filters))
	topics := make([]string, 0, len(filters))
	subs := make([]paho.SubscribeOptions, 0, len(filters))

	for topic, qos := range filters {
		if s, ok := v.subs[topic]; ok {
			old[topic] = s
		}

		v.subs[topic] = subscription{qos: qos, cb: cb}

		topics = append(topics, topic)
		subs = append(subs, paho.SubscribeOptions{Topic: topic, QoS: qos})
	}
	v.mu.Unlock()

	if pending || len(subs) == 0 {
		return completed(nil)
	}

	var reasons []byte

	resp, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs})
	if resp != nil {
		reasons = resp.Reasons
	}

	err = subscriptionAck("subscribe", topics, reasons, err)
	v.recordSubscribe(topics, old, session, err)

	return completed(err)
}

func (v *Client) recordSubscribe(topics []string, old map[string]subscription, session uint64, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	for _, topic := range topics {
		switch {
		case SubscriptionApplied(err, topic):
			s := v.subs[topic]
			s.confirmedSession = session
			v.subs[topic] = s
		default:
			if previous, ok := old[topic]; ok {
				v.subs[topic] = previous
			} else {
				delete(v.subs, topic)
			}
		}
	}
}

func (v *Client) unsubscribe(ctx context.Context, topics []string) mqtt.Token {
	ctx, cancel := context.WithTimeout(ctx, v.opTimeout())
	defer cancel()

	if err := v.lockSubscriptions(ctx); err != nil {
		return completed(err)
	}
	defer v.unlockSubscriptions()

	return v.run(ctx, func(ctx context.Context, cm *autopaho.ConnectionManager) error {
		if len(topics) == 0 {
			return nil
		}

		var reasons []byte

		resp, err := cm.Unsubscribe(ctx, &paho.Unsubscribe{Topics: topics})
		if resp != nil {
			reasons = resp.Reasons
		}

		err = subscriptionAck("unsubscribe", topics, reasons, err)

		v.mu.Lock()
		for _, topic := range topics {
			if SubscriptionApplied(err, topic) {
				delete(v.subs, topic)
			}
		}
		v.mu.Unlock()

		return err
	})
}

// resubscribe restores pending filters without resending filters confirmed in a retained session.
func (v *Client) resubscribe(cm *autopaho.ConnectionManager, connection uint64, sessionPresent bool) {
	ctx, cancel := context.WithTimeout(context.Background(), v.opTimeout())
	defer cancel()

	if err := v.lockSubscriptions(ctx); err != nil {
		v.errs.Printf("courier: could not restore subscriptions: %v", err)

		return
	}
	defer v.unlockSubscriptions()

	session, subs := v.pendingSubscriptions(cm, connection, sessionPresent)
	if len(subs) == 0 {
		return
	}

	resp, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs})
	if resp != nil && len(resp.Reasons) == len(subs) {
		v.mu.Lock()
		for i, sub := range subs {
			if resp.Reasons[i] < reasonFailure {
				s := v.subs[sub.Topic]
				s.confirmedSession = session
				v.subs[sub.Topic] = s
			}
		}
		v.mu.Unlock()
	}

	logResubscribeFailures(v.errs, subs, resp, err)
}

func (v *Client) pendingSubscriptions(
	cm *autopaho.ConnectionManager, connection uint64, sessionPresent bool,
) (uint64, []paho.SubscribeOptions) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.cm != cm || v.connection != connection || !v.up.Load() {
		return 0, nil
	}

	// A new session needs a full replay. A resumed session often has no pending filters.
	capacity := 0
	if !sessionPresent {
		capacity = len(v.subs)
	}

	subs := make([]paho.SubscribeOptions, 0, capacity)

	for topic, s := range v.subs {
		if s.noSub || s.confirmedSession == v.session {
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

	return v.session, subs
}

type partialSubscriptionError struct {
	err     error
	applied map[string]struct{}
}

func (e *partialSubscriptionError) Error() string { return e.err.Error() }
func (e *partialSubscriptionError) Unwrap() error { return e.err }

// SubscriptionApplied reports whether the operation succeeded for topic, including when some other filters failed.
func SubscriptionApplied(err error, topic string) bool {
	if err == nil {
		return true
	}

	var partial *partialSubscriptionError
	if !errors.As(err, &partial) {
		return false
	}

	_, ok := partial.applied[topic]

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
