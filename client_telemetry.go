package courier

import (
	"sort"

	"slices"
)

// MQTTClientInfo contains information about the internal MQTT client
type MQTTClientInfo struct {
	Addresses     []TCPAddress `json:"addresses"`
	ClientID      string       `json:"client_id"`
	Username      string       `json:"username"`
	ResumeSubs    bool         `json:"resume_subs"`
	CleanSession  bool         `json:"clean_session"`
	AutoReconnect bool         `json:"auto_reconnect"`
	Connected     bool         `json:"connected"`
	// Subscriptions contains the topics the client is subscribed to
	// Note: Currently, this field only holds shared subscriptions.
	Subscriptions []string `json:"subscriptions,omitempty"`
}

type infoResponse struct {
	MultiConnMode bool                `json:"multi"`
	PoolMode      bool                `json:"pool"`
	PoolSize      int                 `json:"pool_size,omitempty"`
	Clients       []MQTTClientInfo    `json:"clients,omitempty"`
	Subscriptions map[string]QOSLevel `json:"subscriptions,omitempty"`
}

func (c *Client) infoResponse() *infoResponse {
	subs := c.readSubscriptionMeta()
	ci := c.clientInfo()

	response := &infoResponse{
		MultiConnMode: c.options.multiConnectionMode,
		PoolMode:      c.options.poolEnabled,
		Clients:       ci,
		Subscriptions: subs,
	}

	if c.options.poolEnabled {
		response.PoolSize = c.options.poolSize
	}

	return response
}

func (c *Client) clientInfo() []MQTTClientInfo {
	if c.options.multiConnectionMode || c.options.poolEnabled {
		return c.multiClientInfo()
	}

	return c.singleClientInfo()
}

func (c *Client) readSubscriptionMeta() map[string]QOSLevel {
	c.subMu.RLock()

	subs := make(map[string]QOSLevel, len(c.subscriptions))

	for topic, sub := range c.subscriptions {
		for _, opt := range sub.options {
			switch v := opt.(type) {
			case QOSLevel:
				subs[topic] = v
			}
		}

		// if no QOSLevel Option is provided, default to QOSZero
		if _, ok := subs[topic]; !ok {
			subs[topic] = QOSZero
		}
	}

	c.subMu.RUnlock()

	return subs
}

func (c *Client) multiClientInfo() []MQTTClientInfo {
	c.clientMu.RLock()
	defer c.clientMu.RUnlock()

	if len(c.mqttClients) == 0 {
		return nil
	}

	bl := make([]MQTTClientInfo, 0, len(c.mqttClients))

	for _, s := range c.mqttClients {
		s.mu.Lock()
		subs := s.subsCalled.Values()
		s.mu.Unlock()

		bl = append(bl, transformClientInfo(s.client, subs...))
	}

	sort.Slice(bl, func(i, j int) bool { return bl[i].ClientID < bl[j].ClientID })

	return bl
}

func (c *Client) singleClientInfo() []MQTTClientInfo {
	c.clientMu.RLock()
	defer c.clientMu.RUnlock()

	if c.mqttClient == nil {
		return nil
	}

	return []MQTTClientInfo{transformClientInfo(c.mqttClient)}
}

func transformClientInfo(cc *brokerConnection, subscribedTopics ...string) MQTTClientInfo {
	info := cc.info
	info.Addresses = slices.Clone(info.Addresses)
	info.Connected = cc.IsConnected()
	info.Subscriptions = subscribedTopics

	return info
}
