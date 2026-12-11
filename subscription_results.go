package courier

import (
	"context"
	"sync"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

type subscriptionResultsKey struct{}

type subscriptionOutcome uint8

const (
	subscriptionApplied subscriptionOutcome = 1 << iota
	subscriptionFailed
)

// subscriptionResults carries per-filter outcomes past middleware and across parallel connections.
type subscriptionResults struct {
	mu       sync.Mutex
	outcomes map[string]subscriptionOutcome
}

func (c *Client) captureSubscriptionResults(ctx context.Context) (context.Context, *subscriptionResults) {
	if c.options.mqttVersion != MQTTv5 {
		return ctx, nil
	}

	r := &subscriptionResults{outcomes: make(map[string]subscriptionOutcome)}

	return context.WithValue(ctx, subscriptionResultsKey{}, r), r
}

func recordSubscriptionResult(ctx context.Context, topic string, err error) {
	r, _ := ctx.Value(subscriptionResultsKey{}).(*subscriptionResults)
	if r == nil {
		return
	}

	outcome := subscriptionFailed
	if transport.SubscriptionApplied(err, topic) {
		outcome = subscriptionApplied
	}

	r.mu.Lock()
	r.outcomes[topic] |= outcome
	r.mu.Unlock()
}

func (r *subscriptionResults) outcome(topic string) subscriptionOutcome {
	if r == nil {
		return 0
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	return r.outcomes[topic]
}
