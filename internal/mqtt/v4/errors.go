package mqttv4

import "errors"

var (
	errPublishTimeout        = errors.New("publish timeout")
	errSubscribeTimeout      = errors.New("subscribe timeout")
	errSubscribeMultiTimeout = errors.New("subscribe multiple timeout")
	errUnsubscribeTimeout    = errors.New("unsubscribe timeout")
)
