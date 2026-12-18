package mqttv5

import (
	"bytes"
	"fmt"
	"math"
	"sort"

	"github.com/eclipse/paho.golang/paho"

	"github.com/gojek/courier-go/internal/mqtt/transport"
)

func userProperties(m map[string]string) paho.UserProperties {
	if len(m) == 0 {
		return nil
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	up := make(paho.UserProperties, 0, len(keys))
	for _, k := range keys {
		up.Add(k, m[k])
	}

	return up
}

// packetProperties converts props to PUBLISH properties, nil when there is nothing to send.
func packetProperties(p *transport.Properties) (*paho.PublishProperties, error) {
	if p == nil || (len(p.UserProperties) == 0 && p.ContentType == "" &&
		p.ResponseTopic == "" && len(p.CorrelationData) == 0) {
		return nil, nil
	}

	for _, field := range []struct {
		name string
		size int
	}{
		{"Content Type", len(p.ContentType)},
		{"Response Topic", len(p.ResponseTopic)},
		{"Correlation Data", len(p.CorrelationData)},
	} {
		if field.size > math.MaxUint16 {
			return nil, fmt.Errorf("courier: MQTT v5 %s exceeds %d bytes", field.name, math.MaxUint16)
		}
	}

	for key, value := range p.UserProperties {
		if len(key) > math.MaxUint16 || len(value) > math.MaxUint16 {
			return nil, fmt.Errorf("courier: MQTT v5 User Property key or value exceeds %d bytes", math.MaxUint16)
		}
	}

	return &paho.PublishProperties{
		ContentType:     p.ContentType,
		ResponseTopic:   p.ResponseTopic,
		CorrelationData: p.CorrelationData,
		User:            userProperties(p.UserProperties),
	}, nil
}

// deliveryProperties copies the properties of a received PUBLISH, nil when it carries none.
func deliveryProperties(p *paho.PublishProperties) *transport.Properties {
	if p == nil {
		return nil
	}

	props := &transport.Properties{
		ContentType:     p.ContentType,
		ResponseTopic:   p.ResponseTopic,
		CorrelationData: bytes.Clone(p.CorrelationData),
	}

	if len(p.User) > 0 {
		props.UserProperties = make(map[string]string, len(p.User))
		for _, u := range p.User {
			props.UserProperties[u.Key] = u.Value
		}
	}

	return props
}
