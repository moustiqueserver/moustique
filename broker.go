package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Message represents an MQTT-style message
type Message struct {
	From                string          `json:"from"`
	Topic               string          `json:"topic"`
	Message             string          `json:"message"`
	UpdatedTime         int64           `json:"updated_time"`
	UpdatedNiceDatetime string          `json:"updated_nicedatetime"`
	Subscribers         map[string]bool `json:"subscribers"`
	IP                  string          `json:"ip"`
	Posters             map[string]bool `json:"posters,omitempty"`
	// seq orders system messages; second-resolution UpdatedTime can't tell
	// apart a message published in the same second as a PICKUP.
	seq uint64
}

// Client represents a connected subscriber
type Client struct {
	Name                     string `json:"Name"`
	FirstSeen                int64  `json:"FirstSeen"`
	FirstSeenNiceDatetime    string `json:"FirstSeenNiceDatetime"`
	LatestPickup             int64  `json:"LatestPickup"`
	LatestPickupNiceDatetime string `json:"LatestPickupNiceDatetime"`
	LatestSystemPickup       int64  `json:"LatestSystemPickup"`
	RequestCounter           int    `json:"RequestCounter"`
	IP                       string `json:"IP"`
	Type                     string `json:"Type"` // "http" or "mqtt"
	MQTTClientID             string `json:"MQTTClientID,omitempty"`
	AboutMe                  string `json:"AboutMe,omitempty"` // Client's self-description
	// systemCursor is the highest system message seq this client has been given.
	systemCursor uint64
}

// Provider tracks message posters
type Provider struct {
	Name                   string              `json:"Name"`
	LatestPostsByTopic     map[string]*Message `json:"latest_posts_by_topic"`
	LatestPost             *Message            `json:"latest_post"`
	IP                     string              `json:"IP"`
	FirstSeen              int64               `json:"FirstSeen"`
	FirstSeenNiceDatetime  string              `json:"FirstSeenNiceDatetime"`
	LatestPostTime         int64               `json:"LatestPostTime"`
	LatestPostNiceDatetime string              `json:"LatestPostNiceDatetime"`
	MessageCount           int                 `json:"MessageCount"`
	AboutMe                string              `json:"AboutMe,omitempty"` // Provider's self-description
}

// CrookInfo tracks bad actors making invalid requests
type CrookInfo struct {
	IP                    string `json:"IP"`
	Attempts              int    `json:"Attempts"`
	FirstSeen             int64  `json:"FirstSeen"`
	FirstSeenNiceDatetime string `json:"FirstSeenNiceDatetime"`
	LastSeen              int64  `json:"LastSeen"`
	LastSeenNiceDatetime  string `json:"LastSeenNiceDatetime"`
	BannedAt              int64  `json:"BannedAt"`
	BannedAtNiceDatetime  string `json:"BannedAtNiceDatetime"`
	IsBanned              bool   `json:"IsBanned"`
}

// Broker manages message routing and subscriptions
type Broker struct {
	mu                          sync.RWMutex
	logger                      *log.Logger
	userLogger                  *log.Logger
	userLogPath                 string
	db                          *Database
	debug                       bool
	fail2banJail                string
	fail2banLevel               string
	neverBan                    *neverBanList
	messageQueue                map[string]map[string][]*Message
	systemMessageQueue          map[string][]*Message
	subscriptions               map[string][]string
	clients                     map[string]*Client
	providers                   map[string]*Provider
	crooks                      map[string]*CrookInfo
	subnetBannedIPs             map[string]map[string]int64 // /24 subnet -> ip -> banned_at timestamp
	bannedSubnets               map[string]bool             // subnets already banned via fail2ban
	topicExplosionCache         map[string][]string
	explodeMu                   sync.Mutex // GetTopicDetail calls explodeTopic under RLock only
	messageCount                int64
	minuteMessageCount          int64
	pickupCount                 int64
	getvalCount                 int64
	requestCount                int64
	minuteRequestCount          int64
	serveTime                   float64
	startedTime                 int64
	messageQueueTimeout         time.Duration
	posterStatsTimeout          time.Duration
	minuteRequestCountTimestamp int64
	minuteMessageCountTimestamp int64
	minutePickupCount           int64
	minuteGetvalCount           int64
	minutePickupCountTimestamp  int64
	minuteGetvalCountTimestamp  int64
	messagesProcessed           int64
	mqttClients                 map[string]chan *Message // MQTT client ID -> message channel
	systemEventsBroker          *Broker                  // Broker for publishing system-wide events
	brokerUsername              string                   // Username/owner of this broker
	// kicked: client name -> kick time. The client's next PICKUP gets a
	// one-shot resubscribe so it re-registers instead of polling an empty
	// queue until its own periodic resubscribe.
	kicked map[string]int64
	// systemSeq numbers system messages (see Message.seq).
	systemSeq uint64
	// waiters: client name -> its current long-poll PICKUP (see longpoll.go).
	waiters map[string]*pickupWaiter
	// lpActive counts long-poll calls still blocked, including superseded
	// ones on their way out; lpMaxWaiters caps it.
	lpActive     int
	lpMaxWaiters int
	lp           longPollStats
}

// NewBroker creates a new message broker
// defaultClientInactiveTimeout must comfortably exceed the poll interval of
// sleeping phones (Sailfish/Android ntfy poll every 5 min when idle, and the
// OS can delay that further); at 5 min they were kicked — losing their
// subscriptions and queued messages — on nearly every idle poll.
const defaultClientInactiveTimeout = 15 * time.Minute

const resubscribeTopic = "/server/action/resubscribe"

// kickedMemory bounds how long a kicked client is remembered; one that
// returns later still recovers via its own periodic resubscribe.
const kickedMemory = 24 * time.Hour

func NewBroker(logger *log.Logger, db *Database, debug bool, fail2banJail string, fail2banLevel string, neverBan *neverBanList) *Broker {
	fmt.Printf("Creating new Broker instance\n")
	return &Broker{
		logger:              logger,
		userLogger:          nil,
		userLogPath:         "",
		db:                  db,
		debug:               debug,
		fail2banJail:        fail2banJail,
		fail2banLevel:       fail2banLevel,
		neverBan:            neverBan,
		messageQueue:        make(map[string]map[string][]*Message),
		systemMessageQueue:  make(map[string][]*Message),
		subscriptions:       make(map[string][]string),
		clients:             make(map[string]*Client),
		providers:           make(map[string]*Provider),
		crooks:              make(map[string]*CrookInfo),
		subnetBannedIPs:     make(map[string]map[string]int64),
		bannedSubnets:       make(map[string]bool),
		topicExplosionCache: make(map[string][]string),
		messageQueueTimeout: defaultClientInactiveTimeout,
		posterStatsTimeout:  1 * time.Hour,
		startedTime:         time.Now().Unix(),
		mqttClients:         make(map[string]chan *Message),
		kicked:              make(map[string]int64),
		waiters:             make(map[string]*pickupWaiter),
		lpMaxWaiters:        maxLongPollWaitersPerBroker,
	}
}

// SetUserLogger sets up user-specific logging
func (b *Broker) SetUserLogger(userLogger *log.Logger, logPath string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.userLogger = userLogger
	b.userLogPath = logPath
}

// LogUser logs to the user-specific log
func (b *Broker) LogUser(format string, v ...interface{}) {
	if b.userLogger != nil {
		b.userLogger.Printf(format, v...)
	}
}

// GetUserLogPath returns the path to the user log file
func (b *Broker) GetUserLogPath() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.userLogPath
}

// SetSystemEventsBroker sets the broker used for publishing system-wide events
func (b *Broker) SetSystemEventsBroker(broker *Broker, username string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.systemEventsBroker = broker
	b.brokerUsername = username
}

// publishSystemEvent publishes an event to the system events broker if configured
// Uses PublishEvent for subscription-based routing (not broadcast)
func (b *Broker) publishSystemEvent(topic string, data map[string]interface{}) {
	// Skip if no system events broker configured, or if we ARE the system events broker
	// (to avoid deadlock from recursive lock)
	if b.systemEventsBroker == nil || b.systemEventsBroker == b {
		return
	}
	message := formatJSON(data)
	b.systemEventsBroker.PublishEvent(topic, message)
}

// Subscribe adds a client subscription to a topic
func (b *Broker) Subscribe(topic, clientName, ip string) error {
	return b.SubscribeWithType(topic, clientName, ip, "http", "")
}

// SubscribeWithType adds a client subscription to a topic with client type
func (b *Broker) SubscribeWithType(topic, clientName, ip, clientType, mqttClientID string) error {
	if clientName == "" {
		return fmt.Errorf("client name cannot be empty")
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().Unix()

	if _, exists := b.clients[clientName]; !exists {
		delete(b.kicked, clientName)
		b.clients[clientName] = &Client{
			Name:                     clientName,
			FirstSeen:                now,
			FirstSeenNiceDatetime:    formatNiceDateTime(now),
			LatestPickup:             now,
			LatestPickupNiceDatetime: formatNiceDateTime(now),
			LatestSystemPickup:       now,
			systemCursor:             b.systemSeq,
			RequestCounter:           0,
			IP:                       ip,
			Type:                     clientType,
			MQTTClientID:             mqttClientID,
		}
		if b.debug {
			b.logger.Printf("New %s client: %s from IP: %s", clientType, clientName, ip)
		}
		b.LogUser("New %s client: %s from IP: %s", clientType, clientName, ip)

		// Publish system event for new client
		b.publishSystemEvent("/system/event/client/new", map[string]interface{}{
			"broker":     b.brokerUsername,
			"client_id":  clientName,
			"ip":         ip,
			"type":       clientType,
			"first_seen": formatNiceDateTime(now),
			"timestamp":  now,
		})
	} else {
		// Update existing client
		existingClient := b.clients[clientName]

		// Update MQTT client ID if provided (may coexist with HTTP)
		if mqttClientID != "" {
			existingClient.MQTTClientID = mqttClientID
			existingClient.Type = "mqtt" // Just for stats/tracking
		}

		existingClient.IP = ip
	}

	if !contains(b.subscriptions[topic], clientName) {
		b.subscriptions[topic] = append(b.subscriptions[topic], clientName)
		b.LogUser("Client %s subscribed to topic: %s", clientName, topic)
	}

	if b.messageQueue[clientName] == nil {
		b.messageQueue[clientName] = make(map[string][]*Message)
	}

	client := b.clients[clientName]
	client.LatestPickup = now
	client.LatestPickupNiceDatetime = formatNiceDateTime(now)
	client.RequestCounter++

	if b.debug {
		b.logger.Printf("Added subscription %s for %s", topic, clientName)
	}

	return nil
}

// Publish publishes a message to a topic
func (b *Broker) Publish(topic, message, from, ip string, updatedTime int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.messagesProcessed++
	b.messageCount++
	if b.messageCount%1000 == 0 {
		b.logger.Printf("%s Processed %d messages", formatNiceDateTime(time.Now().Unix()), b.messageCount)
	}
	if b.minuteMessageCountTimestamp == 0 || time.Now().Unix()-b.minuteMessageCountTimestamp > 60 {
		b.minuteMessageCountTimestamp = time.Now().Unix()
		b.minuteMessageCount = 0
	}
	b.minuteMessageCount++

	if from == "" {
		from = "UNKNOWN"
	}

	msg := &Message{
		From:                from,
		Topic:               topic,
		Message:             message,
		UpdatedTime:         updatedTime,
		UpdatedNiceDatetime: formatNiceDateTime(updatedTime),
		Subscribers:         make(map[string]bool),
		IP:                  ip,
	}

	provider, exists := b.providers[from]
	if !exists {
		provider = &Provider{
			Name:                  from,
			LatestPostsByTopic:    make(map[string]*Message),
			FirstSeen:             updatedTime,
			FirstSeenNiceDatetime: formatNiceDateTime(updatedTime),
			MessageCount:          0,
		}
		b.providers[from] = provider

		// Publish system event for new provider
		b.publishSystemEvent("/system/event/provider/new", map[string]interface{}{
			"broker":     b.brokerUsername,
			"provider":   from,
			"ip":         ip,
			"first_seen": formatNiceDateTime(updatedTime),
			"timestamp":  updatedTime,
		})
	}

	provider.LatestPostsByTopic[topic] = msg
	provider.LatestPost = msg
	provider.IP = ip
	provider.LatestPostTime = updatedTime
	provider.LatestPostNiceDatetime = formatNiceDateTime(updatedTime)
	provider.MessageCount++

	topics := b.explodeTopic(topic)
	topics = append(topics, "#")

	for _, wildcardTopic := range topics {

		if clients, ok := b.subscriptions[wildcardTopic]; ok {

			for _, clientName := range clients {
				b.deliverLocked(clientName, wildcardTopic, msg)
			}
		}
	}

	// Accumulate posters across restarts: merge previous Posters map from DB.
	msg.Posters = map[string]bool{from: true}
	if raw, err := b.db.GetValue(topic); err == nil {
		var prev Message
		if json.Unmarshal([]byte(raw), &prev) == nil {
			for p := range prev.Posters {
				msg.Posters[p] = true
			}
			// Backward compat: old messages had From but no Posters map.
			if len(prev.Posters) == 0 && prev.From != "" {
				msg.Posters[prev.From] = true
			}
		}
	}

	if err := b.db.SaveValue(topic, msg); err != nil {
		return fmt.Errorf("failed to save value: %w", err)
	}

	return nil
}

// PublishSystemMessage publishes a system message that will be delivered to all clients (broadcast)
// Use this for /server/action/* messages like resubscribe
func (b *Broker) PublishSystemMessage(topic, message string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().Unix()
	msg := &Message{
		From:                "SERVER",
		Topic:               topic,
		Message:             message,
		UpdatedTime:         now,
		UpdatedNiceDatetime: formatNiceDateTime(now),
		Subscribers:         make(map[string]bool),
		IP:                  "127.0.0.1",
	}

	b.systemSeq++
	msg.seq = b.systemSeq
	b.systemMessageQueue[topic] = append(b.systemMessageQueue[topic], msg)
	b.signalAllWaitersLocked()

	if b.debug {
		b.logger.Printf("Published system message to topic: %s", topic)
	}
	b.LogUser("Published system message to topic: %s", topic)
}

// PublishEvent publishes an event to subscribers (subscription-based routing)
// Use this for /system/event/* messages - only delivered to clients who subscribed
// This method is safe to call from another broker (no deadlock with self)
func (b *Broker) PublishEvent(topic, message string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().Unix()
	msg := &Message{
		From:                "SYSTEM",
		Topic:               topic,
		Message:             message,
		UpdatedTime:         now,
		UpdatedNiceDatetime: formatNiceDateTime(now),
		Subscribers:         make(map[string]bool),
		IP:                  "127.0.0.1",
	}

	// Find matching subscribers using topic explosion (supports wildcards like +, #)
	topics := b.explodeTopic(topic)
	topics = append(topics, "#")

	for _, wildcardTopic := range topics {
		if clients, ok := b.subscriptions[wildcardTopic]; ok {
			for _, clientName := range clients {
				b.deliverLocked(clientName, wildcardTopic, msg)
			}
		}
	}

	if b.debug && len(msg.Subscribers) > 0 {
		b.logger.Printf("Published event to topic %s (%d subscribers)", topic, len(msg.Subscribers))
	}
}

// Pickup retrieves messages for a client. It also ends any long-poll PICKUP
// the same client still has waiting: there is one consumer per client name.
func (b *Broker) Pickup(clientName, ip string) (map[string][]*Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.countPickupLocked()
	b.supersedeWaiterLocked(clientName)
	return b.takeLocked(clientName, ip), nil
}

func (b *Broker) countPickupLocked() {
	b.pickupCount++
	if b.minutePickupCountTimestamp == 0 || time.Now().Unix()-b.minutePickupCountTimestamp > 60 {
		b.minutePickupCountTimestamp = time.Now().Unix()
		b.minutePickupCount = 0
	}
	b.minutePickupCount++
}

// takeLocked empties clientName's queues into the PICKUP result. Caller holds b.mu.
func (b *Broker) takeLocked(clientName, ip string) map[string][]*Message {
	normalMessages := b.messageQueue[clientName]

	b.messageQueue[clientName] = make(map[string][]*Message)

	systemMessages := b.getSystemMessages(clientName)

	result := make(map[string][]*Message)
	for topic, msgs := range normalMessages {
		msgsCopy := make([]*Message, len(msgs))
		copy(msgsCopy, msgs)
		result[topic] = msgsCopy
	}
	for topic, msgs := range systemMessages {
		msgsCopy := make([]*Message, len(msgs))
		copy(msgsCopy, msgs)
		//result[topic] = append(result[topic], msgsCopy...)
		result[topic] = msgsCopy
	}

	if client, exists := b.clients[clientName]; exists {
		now := time.Now().Unix()
		client.LatestPickup = now
		client.LatestPickupNiceDatetime = formatNiceDateTime(now)
		client.LatestSystemPickup = now
		client.RequestCounter++
		client.IP = ip // Update IP in case it changed
	} else {
		if b.debug {
			b.logger.Printf("Pickup request for unknown client: %s", clientName)
		}
		if _, wasKicked := b.kicked[clientName]; wasKicked {
			delete(b.kicked, clientName)
			if _, has := result[resubscribeTopic]; !has {
				now := time.Now().Unix()
				result[resubscribeTopic] = []*Message{{
					From:                "SERVER",
					Topic:               resubscribeTopic,
					Message:             "kicked",
					UpdatedTime:         now,
					UpdatedNiceDatetime: formatNiceDateTime(now),
					Subscribers:         make(map[string]bool),
					IP:                  "127.0.0.1",
				}}
			}
			b.LogUser("Sent one-shot resubscribe to previously kicked client %s", clientName)
		}
	}

	return result
}

// GetValue retrieves a stored value by key
func (b *Broker) GetValue(key string) (*Message, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	b.getvalCount++
	if b.minuteGetvalCountTimestamp == 0 || time.Now().Unix()-b.minuteGetvalCountTimestamp > 60 {
		b.minuteGetvalCountTimestamp = time.Now().Unix()
		b.minuteGetvalCount = 0
	}
	b.minuteGetvalCount++

	value, err := b.db.GetValue(key)
	if err != nil {
		return nil, err
	}

	var msg Message
	if err := json.Unmarshal([]byte(value), &msg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal value: %w", err)
	}

	return &msg, nil
}

// GetKeys retrieves all topics/keys as []string
func (b *Broker) GetKeysByRegex() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()

	keys := b.db.GetKeys()
	return keys
}

// GetValuesByRegex retrieves values matching a regex pattern
func (b *Broker) GetValuesByRegex(pattern string) (map[string]*Message, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}

	keys := b.db.GetKeysByRegex(re)
	result := make(map[string]*Message)

	for _, key := range keys {
		value, err := b.db.GetValue(key)
		if err != nil {
			continue
		}

		var msg Message
		if err := json.Unmarshal([]byte(value), &msg); err != nil {
			continue
		}

		result[key] = &msg
	}

	return result, nil
}

// PutValue stores a value
func (b *Broker) PutValue(valname, val, message, from string, updatedTime int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if val == "" {
		val = message
	}

	msg := &Message{
		Message:             val,
		UpdatedTime:         updatedTime,
		UpdatedNiceDatetime: formatNiceDateTime(updatedTime),
		From:                from,
	}

	// Accumulate posters across restarts: merge previous Posters map from DB.
	msg.Posters = map[string]bool{from: true}
	if raw, err := b.db.GetValue(valname); err == nil {
		var prev Message
		if json.Unmarshal([]byte(raw), &prev) == nil {
			for p := range prev.Posters {
				msg.Posters[p] = true
			}
			// Backward compat: old messages had From but no Posters map.
			if len(prev.Posters) == 0 && prev.From != "" {
				msg.Posters[prev.From] = true
			}
		}
	}

	return b.db.SaveValue(valname, msg)
}

// DeleteValue removes all stored values whose key equals topic or starts with topic + "/".
// Also purges any matching topics from in-flight message queues.
// Returns the number of deleted database entries.
func (b *Broker) DeleteValue(topic string) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Delete from database (in-memory map + SQLite)
	count := b.db.DeleteByPrefix(topic)

	// Purge matching topics from all client message queues
	childPrefix := topic + "/"
	for clientName, topicMap := range b.messageQueue {
		for t := range topicMap {
			if t == topic || strings.HasPrefix(t, childPrefix) {
				delete(b.messageQueue[clientName], t)
			}
		}
	}

	return count, nil
}

// GetStats returns broker statistics
func (b *Broker) GetStats() map[string]interface{} {
	b.mu.RLock()
	defer b.mu.RUnlock()

	now := time.Now().Unix()
	secsRunning := now - b.startedTime
	if secsRunning == 0 {
		secsRunning = 1
	}
	if b.requestCount == 0 {
		b.requestCount = 1
	}
	if b.minuteRequestCountTimestamp == 0 {
		b.minuteRequestCountTimestamp = now
	}
	if b.minuteMessageCountTimestamp == 0 {
		b.minuteMessageCountTimestamp = now
	}
	if b.minutePickupCountTimestamp == 0 {
		b.minutePickupCountTimestamp = now
	}
	if b.minuteGetvalCountTimestamp == 0 {
		b.minuteGetvalCountTimestamp = now
	}

	numGoroutines := runtime.NumGoroutine()

	// Count stored values
	valuesCount := 0
	if b.db != nil {
		valuesCount = b.db.CountValues()
	}

	// Calculate per-second rates for last minute with safety checks to avoid division by zero
	requestsElapsed := now - b.minuteRequestCountTimestamp
	if requestsElapsed == 0 {
		requestsElapsed = 1
	}
	messagesElapsed := now - b.minuteMessageCountTimestamp
	if messagesElapsed == 0 {
		messagesElapsed = 1
	}
	pickupsElapsed := now - b.minutePickupCountTimestamp
	if pickupsElapsed == 0 {
		pickupsElapsed = 1
	}
	getvalsElapsed := now - b.minuteGetvalCountTimestamp
	if getvalsElapsed == 0 {
		getvalsElapsed = 1
	}

	return map[string]interface{}{
		"started":              formatNiceDateTime(b.startedTime),
		"memory_usage":         "N/A",
		"subscription_count":   len(b.subscriptions),
		"goroutines":           numGoroutines,
		"average_request_time": b.serveTime / float64(b.requestCount),
		"values":               valuesCount,
		"long_poll":            b.longPollStatsLocked(),
		"clients": map[string]interface{}{
			"subscribers": len(b.messageQueue),
			"posters":     len(b.providers),
		},
		"requests": map[string]interface{}{
			"per_second":             float64(b.requestCount) / float64(secsRunning),
			"per_second_last_minute": float64(b.minuteRequestCount) / float64(requestsElapsed),
			"total":                  b.requestCount,
			"pickups": map[string]interface{}{
				"per_second":             float64(b.pickupCount) / float64(secsRunning),
				"per_second_last_minute": float64(b.minutePickupCount) / float64(pickupsElapsed),
				"total":                  b.pickupCount,
			},
			"processed": map[string]interface{}{
				"per_second":             float64(b.messageCount) / float64(secsRunning),
				"per_second_last_minute": float64(b.minuteMessageCount) / float64(messagesElapsed),
				"total":                  b.messageCount,
			},
			"getvals": map[string]interface{}{
				"per_second":             float64(b.getvalCount) / float64(secsRunning),
				"per_second_last_minute": float64(b.minuteGetvalCount) / float64(getvalsElapsed),
				"total":                  b.getvalCount,
			},
		},
	}
}

func (b *Broker) explodeTopic(topic string) []string {
	b.explodeMu.Lock()
	defer b.explodeMu.Unlock()
	if cached, exists := b.topicExplosionCache[topic]; exists {
		return cached
	}

	var patterns []string
	sections := strings.Split(topic, "/")

	// Loopa från sista elementet ner till index 1
	for i := len(sections) - 1; i >= 1; i-- {
		// Huvudmönster: map { $_ eq $sections[$i] ? $_ : '+' } @sections[$i..$#sections]
		// Jämför varje element från i till slutet med sections[i] själv
		beforeI := sections[:i]
		fromI := sections[i:]
		targetValue := sections[i] // Detta är nyckeln!

		// Ersätt alla element i fromI som INTE är lika med targetValue till +
		mappedFromI := make([]string, len(fromI))
		for j, sec := range fromI {
			if sec == targetValue {
				mappedFromI[j] = sec
			} else {
				mappedFromI[j] = "+"
			}
		}

		patternParts := make([]string, 0, len(sections))
		patternParts = append(patternParts, beforeI...)
		patternParts = append(patternParts, mappedFromI...)
		pattern := strings.Join(patternParts, "/")
		patterns = append(patterns, pattern)

		// "Insprängt wildcard": sätt in + FÖRE position i
		// if($i>2 && $i <= $#sections)
		if i > 2 && i <= len(sections)-1 {
			beforeIMinus1 := sections[:i-1]
			fromI := sections[i:]

			insprangtParts := make([]string, 0, len(sections)+1)
			insprangtParts = append(insprangtParts, beforeIMinus1...)
			insprangtParts = append(insprangtParts, "+")
			insprangtParts = append(insprangtParts, fromI...)
			insprangt := strings.Join(insprangtParts, "/")
			patterns = append(patterns, insprangt)
		}
	}

	// Lägg INTE till original topic här - den ska vara först!
	// Perl pushar in i början, så vi måste prependa
	// A topic with repeated level values (e.g. /a/x/x) yields the same pattern
	// more than once, which would deliver the message twice.
	result := make([]string, 0, len(patterns))
	seen := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		if !seen[p] {
			seen[p] = true
			result = append(result, p)
		}
	}

	b.topicExplosionCache[topic] = result
	return result
}

func (b *Broker) getSystemMessages(clientName string) map[string][]*Message {
	result := make(map[string][]*Message)

	client, exists := b.clients[clientName]
	if !exists {
		// Okänd klient - ge alla systemmeddelanden
		if b.debug {
			b.logger.Printf("getSystemMessages: unknown client %s, returning all system messages", clientName)
		}
		return b.systemMessageQueue
	}

	cursor := client.systemCursor
	client.systemCursor = b.systemSeq
	client.LatestSystemPickup = time.Now().Unix()

	for topic, messages := range b.systemMessageQueue {
		var deliver []*Message
		for _, msg := range messages {
			if msg.seq > cursor {
				deliver = append(deliver, msg)
			}
		}
		if len(deliver) > 0 {
			result[topic] = deliver
		}
	}

	return result
}

// StartMaintenance starts background maintenance tasks
func (b *Broker) StartMaintenance(ctx context.Context) {
	if b.debug {
		b.logger.Printf("StartMaintenance: Starting background maintenance tasks")
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	counter := 0
	for {
		select {
		case <-ctx.Done():
			if b.debug {
				b.logger.Printf("StartMaintenance: Context cancelled, stopping maintenance")
			}
			return
		case <-ticker.C:
			counter++
			if counter%4 == 0 {
				if b.debug {
					b.logger.Printf("Running maintenance cycle %d", counter)
				}
				b.kickInactiveClients()
				b.clearOldPosters()
				b.clearOldSystemEvents()
			}
		}
	}
}

// SetClientInactiveTimeout sets how long an HTTP client may go without a
// PICKUP before kickInactiveClients drops it (and its subscriptions and
// queue). d <= 0 leaves the current value.
func (b *Broker) SetClientInactiveTimeout(d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	b.messageQueueTimeout = d
	b.mu.Unlock()
}

// kickedClientInfo holds info about a kicked client for deferred event publishing
type kickedClientInfo struct {
	name     string
	ip       string
	lastSeen string
}

func (b *Broker) kickInactiveClients() {
	now := time.Now().Unix()
	var kickedClients []kickedClientInfo

	// Phase 1: Collect and remove clients while holding lock
	b.mu.Lock()
	for clientName, client := range b.clients {
		if b.hasActiveMQTTLocked(client) {
			continue // connected MQTT clients never call PICKUP; mochi handles their liveness
		}
		if b.waiters[clientName] != nil {
			continue // blocked in a long-poll PICKUP right now
		}
		if now-client.LatestPickup > int64(b.messageQueueTimeout.Seconds()) {
			// Collect info for later event publishing
			kickedClients = append(kickedClients, kickedClientInfo{
				name:     clientName,
				ip:       client.IP,
				lastSeen: client.LatestPickupNiceDatetime,
			})

			// Log immediately (doesn't need lock release)
			b.logger.Printf("⏏️  KICKED CLIENT: %s (inactive since %s, IP: %s)",
				clientName, client.LatestPickupNiceDatetime, client.IP)
			b.LogUser("Kicked client %s due to inactivity (last seen: %s)",
				clientName, client.LatestPickupNiceDatetime)

			// Remove from subscriptions
			for topic := range b.subscriptions {
				b.subscriptions[topic] = removeString(b.subscriptions[topic], clientName)
				if len(b.subscriptions[topic]) == 0 {
					delete(b.subscriptions, topic)
				}
			}

			delete(b.messageQueue, clientName)
			delete(b.clients, clientName)
			b.kicked[clientName] = now
		}
	}
	for name, at := range b.kicked {
		if now-at > int64(kickedMemory.Seconds()) {
			delete(b.kicked, name)
		}
	}
	brokerUsername := b.brokerUsername
	b.mu.Unlock()

	// Phase 2: Publish events without holding lock (avoids deadlock)
	for _, kicked := range kickedClients {
		// Publish to this broker (for user's own monitoring)
		b.PublishSystemMessage("/system/event/client/kicked", formatJSON(map[string]interface{}{
			"client_id": kicked.name,
			"ip":        kicked.ip,
			"last_seen": kicked.lastSeen,
			"reason":    "inactivity",
		}))

		// Publish to system events broker (for admin monitoring, subscription-based)
		if b.systemEventsBroker != nil && b.systemEventsBroker != b {
			b.systemEventsBroker.PublishEvent("/system/event/client/kicked", formatJSON(map[string]interface{}{
				"broker":    brokerUsername,
				"client_id": kicked.name,
				"ip":        kicked.ip,
				"last_seen": kicked.lastSeen,
				"reason":    "inactivity",
				"timestamp": now,
			}))
		}
	}

	if len(kickedClients) > 0 {
		b.logger.Printf("Maintenance: Kicked %d inactive client(s)", len(kickedClients))
	}
}

func (b *Broker) clearOldPosters() {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().Unix()
	for posterName, provider := range b.providers {
		if provider.LatestPost != nil &&
			now-provider.LatestPost.UpdatedTime > int64(b.posterStatsTimeout.Seconds()) {
			delete(b.providers, posterName)
		}
	}
}

func (b *Broker) clearOldSystemEvents() {
	b.mu.Lock()
	defer b.mu.Unlock()

	cutoff := time.Now().Unix() - int64((10 * time.Minute).Seconds())
	for topic, messages := range b.systemMessageQueue {
		var keep []*Message
		for _, msg := range messages {
			if msg.UpdatedTime > cutoff {
				keep = append(keep, msg)
			}
		}
		if len(keep) == 0 {
			delete(b.systemMessageQueue, topic)
		} else {
			b.systemMessageQueue[topic] = keep
		}
	}
}

// GetClients returns list of client information
func (b *Broker) GetClients() []*Client {
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Use messageQueue to find active clients (those with queues)
	// and return their Client info if available
	clients := make([]*Client, 0, len(b.messageQueue))
	for clientName := range b.messageQueue {
		if client, exists := b.clients[clientName]; exists {
			clients = append(clients, client)
		} else {
			// Fallback: create minimal client info if not in clients map
			clients = append(clients, &Client{
				Name: clientName,
			})
		}
	}
	return clients
}

// GetPosters returns list of poster information
func (b *Broker) GetPosters() []*Provider {
	b.mu.RLock()
	defer b.mu.RUnlock()

	posters := make([]*Provider, 0, len(b.providers))
	for _, provider := range b.providers {
		posters = append(posters, provider)
	}
	return posters
}

// GetTopics returns all topics
func (b *Broker) GetTopics() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()

	return b.db.GetKeys()
}

// extractSubnet24 returns the /24 subnet string for an IPv4 address (e.g. "1.2.3.4" → "1.2.3.0/24").
// Returns "" for non-IPv4 addresses.
func extractSubnet24(ip string) string {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return ""
	}
	return parts[0] + "." + parts[1] + "." + parts[2] + ".0/24"
}

// shouldBanForReason determines if an IP should be banned based on fail2ban level and reason
func (b *Broker) shouldBanForReason(reason string) bool {
	if b.fail2banJail == "" {
		return false // fail2ban disabled
	}

	switch b.fail2banLevel {
	case "minimal":
		// Only ban endpoint scanning
		return reason == "invalid_endpoint"
	case "relaxed":
		// Ban endpoint scanning and authentication failures
		return reason == "invalid_endpoint" || reason == "invalid_credentials"
	case "normal":
		// Ban endpoint scanning, auth failures, and validation errors
		return reason == "invalid_endpoint" || reason == "invalid_credentials" || reason == "validation_error"
	case "strict":
		// Ban everything including oversized requests and rate limits
		return true
	default:
		// Default to normal
		return reason == "invalid_endpoint" || reason == "invalid_credentials" || reason == "validation_error"
	}
}

// crookEventInfo holds info about crook events for deferred publishing
type crookEventInfo struct {
	isNew        bool
	isBanned     bool
	ip           string
	reason       string
	firstSeen    string
	bannedAt     string
	attempts     int
	timestamp    int64
	subnetBanned bool
	subnet       string
	subnetCount  int
}

// RecordInvalidRequest records an invalid request from an IP and bans if needed
// reason can be: invalid_endpoint, invalid_credentials, validation_error, oversized_request, rate_limit_exceeded
func (b *Broker) RecordInvalidRequest(ip string, reason string) {
	if ip == "" || ip == "UNKNOWN" {
		return
	}
	if b.neverBan.contains(ip) {
		return
	}

	now := time.Now().Unix()
	var eventInfo crookEventInfo
	var brokerUsername string

	// Phase 1: Update state while holding lock
	b.mu.Lock()
	crook, exists := b.crooks[ip]
	if !exists {
		// First offense - create entry
		crook = &CrookInfo{
			IP:                    ip,
			Attempts:              1,
			FirstSeen:             now,
			FirstSeenNiceDatetime: formatNiceDateTime(now),
			LastSeen:              now,
			LastSeenNiceDatetime:  formatNiceDateTime(now),
			IsBanned:              false,
		}
		b.crooks[ip] = crook

		eventInfo.isNew = true
		eventInfo.ip = ip
		eventInfo.reason = reason
		eventInfo.firstSeen = formatNiceDateTime(now)
		eventInfo.timestamp = now

		if b.debug {
			b.logger.Printf("Recording invalid request from new IP: %s (reason: %s)", ip, reason)
		}
	} else {
		// Repeat offender
		crook.Attempts++
		crook.LastSeen = now
		crook.LastSeenNiceDatetime = formatNiceDateTime(now)
	}

	// Check if we should ban
	if !crook.IsBanned && b.shouldBanForReason(reason) {
		crook.IsBanned = true
		crook.BannedAt = now
		crook.BannedAtNiceDatetime = formatNiceDateTime(now)

		b.logger.Printf("[IP ban] Banning IP %s after %d invalid attempts (reason: %s, level: %s)", ip, crook.Attempts, reason, b.fail2banLevel)
		b.LogUser("Banned IP: %s (attempts: %d, reason: %s)", ip, crook.Attempts, reason)

		eventInfo.isBanned = true
		eventInfo.ip = ip
		eventInfo.reason = reason
		eventInfo.attempts = crook.Attempts
		eventInfo.bannedAt = formatNiceDateTime(now)
		eventInfo.timestamp = now

		// Execute fail2ban command in background
		go func(jail string) {
			cmd := exec.Command("sudo", "fail2ban-client", "set", jail, "banip", ip)
			if err := cmd.Run(); err != nil {
				b.logger.Printf("Warning: Failed to ban IP %s via fail2ban jail %s: %v", ip, jail, err)
			}
		}(b.fail2banJail)

		// Check if the /24 subnet should also be banned
		if subnet := extractSubnet24(ip); subnet != "" && !b.bannedSubnets[subnet] {
			cutoff := now - 24*60*60
			if b.subnetBannedIPs[subnet] == nil {
				b.subnetBannedIPs[subnet] = make(map[string]int64)
			}
			b.subnetBannedIPs[subnet][ip] = now

			count := 0
			for _, ts := range b.subnetBannedIPs[subnet] {
				if ts > cutoff {
					count++
				}
			}

			if count >= 2 {
				b.bannedSubnets[subnet] = true
				b.logger.Printf("[Subnet ban] Banning subnet %s — %d unique IPs from this subnet banned in last 24h, latest: %s (reason: %s)", subnet, count, ip, reason)
				b.LogUser("Banned subnet: %s (%d unique IPs banned in last 24h, latest: %s)", subnet, count, ip)

				eventInfo.subnetBanned = true
				eventInfo.subnet = subnet
				eventInfo.subnetCount = count

				go func(jail, sn string) {
					cmd := exec.Command("sudo", "fail2ban-client", "set", jail, "banip", sn)
					if err := cmd.Run(); err != nil {
						b.logger.Printf("Warning: Failed to ban subnet %s via fail2ban jail %s: %v", sn, jail, err)
					}
				}(b.fail2banJail, subnet)
			}
		}
	}

	brokerUsername = b.brokerUsername
	systemEventsBroker := b.systemEventsBroker
	b.mu.Unlock()

	// Phase 2: Publish events without holding lock
	if eventInfo.isNew {
		// Publish to this broker
		b.PublishSystemMessage(
			"/server/notification/unauthorized_connection",
			fmt.Sprintf("Unauthorized connection attempt from %s (reason: %s)", ip, reason),
		)

		// Publish to system events broker (subscription-based)
		if systemEventsBroker != nil && systemEventsBroker != b {
			systemEventsBroker.PublishEvent("/system/event/crook/new", formatJSON(map[string]interface{}{
				"broker":     brokerUsername,
				"ip":         eventInfo.ip,
				"reason":     eventInfo.reason,
				"first_seen": eventInfo.firstSeen,
				"timestamp":  eventInfo.timestamp,
			}))
		}
	}

	if eventInfo.isBanned {
		if systemEventsBroker != nil && systemEventsBroker != b {
			systemEventsBroker.PublishEvent("/system/event/ip/banned", formatJSON(map[string]interface{}{
				"broker":    brokerUsername,
				"ip":        eventInfo.ip,
				"reason":    eventInfo.reason,
				"attempts":  eventInfo.attempts,
				"banned_at": eventInfo.bannedAt,
				"timestamp": eventInfo.timestamp,
			}))
		}
	}

	if eventInfo.subnetBanned {
		if systemEventsBroker != nil && systemEventsBroker != b {
			systemEventsBroker.PublishEvent("/system/event/subnet/banned", formatJSON(map[string]interface{}{
				"broker":       brokerUsername,
				"subnet":       eventInfo.subnet,
				"trigger_ip":   eventInfo.ip,
				"subnet_count": eventInfo.subnetCount,
				"reason":       eventInfo.reason,
				"banned_at":    eventInfo.bannedAt,
				"timestamp":    eventInfo.timestamp,
			}))
		}
	}
}

// GetCrooks returns list of banned IPs
func (b *Broker) GetCrooks() []*CrookInfo {
	b.mu.RLock()
	defer b.mu.RUnlock()

	crooks := make([]*CrookInfo, 0, len(b.crooks))
	for _, crook := range b.crooks {
		crooks = append(crooks, crook)
	}
	return crooks
}

// ClientDetail contains detailed information about a client
type ClientDetail struct {
	*Client
	Subscriptions   []string `json:"Subscriptions"`
	PendingMessages int      `json:"PendingMessages"`
	QueuedTopics    []string `json:"QueuedTopics"`
}

// GetClientDetail returns detailed information about a specific client
func (b *Broker) GetClientDetail(clientName string) *ClientDetail {
	b.mu.RLock()
	defer b.mu.RUnlock()

	client, exists := b.clients[clientName]
	if !exists {
		return nil
	}

	// Get subscriptions for this client
	subscriptions := []string{}
	for topic, clients := range b.subscriptions {
		for _, name := range clients {
			if name == clientName {
				subscriptions = append(subscriptions, topic)
				break
			}
		}
	}

	// Get pending message count and queued topics
	pendingMessages := 0
	queuedTopics := []string{}
	if queue, exists := b.messageQueue[clientName]; exists {
		for topic, msgs := range queue {
			pendingMessages += len(msgs)
			if len(msgs) > 0 {
				queuedTopics = append(queuedTopics, topic)
			}
		}
	}

	return &ClientDetail{
		Client:          client,
		Subscriptions:   subscriptions,
		PendingMessages: pendingMessages,
		QueuedTopics:    queuedTopics,
	}
}

// ProviderDetail contains detailed information about a provider/poster
type ProviderDetail struct {
	*Provider
	Topics []string `json:"Topics"` // Topics this provider has posted to
}

// GetProviderDetail returns detailed information about a specific provider
func (b *Broker) GetProviderDetail(providerName string) *ProviderDetail {
	b.mu.RLock()
	defer b.mu.RUnlock()

	provider, exists := b.providers[providerName]
	if !exists {
		return nil
	}

	// Get topics this provider has posted to
	topics := []string{}
	for topic := range provider.LatestPostsByTopic {
		topics = append(topics, topic)
	}

	return &ProviderDetail{
		Provider: provider,
		Topics:   topics,
	}
}

// TopicDetail holds live subscriber and poster info for a single topic.
type TopicDetail struct {
	Topic       string   `json:"topic"`
	Subscribers []string `json:"subscribers"`
	Posters     []string `json:"posters"`
}

// GetTopicDetail returns subscribers and active posters for the given topic.
// Posters are collected from two sources:
//   - b.providers: updated by pub/sub POST operations
//   - stored value From field: set by PUTVAL operations
func (b *Broker) GetTopicDetail(topic string) *TopicDetail {
	b.mu.RLock()
	defer b.mu.RUnlock()

	// Collect subscribers: exact match + wildcard patterns that match this topic
	subSet := make(map[string]bool)
	for _, name := range b.subscriptions[topic] {
		subSet[name] = true
	}
	// Check wildcard subscription keys (e.g. /sensors/+/temp) that match the concrete topic
	for _, wildcardPattern := range b.explodeTopic(topic) {
		for _, name := range b.subscriptions[wildcardPattern] {
			subSet[name] = true
		}
	}
	// Also check "#" catch-all subscriptions
	for _, name := range b.subscriptions["#"] {
		subSet[name] = true
	}
	subs := make([]string, 0, len(subSet))
	for name := range subSet {
		subs = append(subs, name)
	}

	// Use a set to deduplicate across both sources
	posterSet := make(map[string]bool)

	// Source 1: active pub/sub providers
	for name, provider := range b.providers {
		if _, ok := provider.LatestPostsByTopic[topic]; ok {
			posterSet[name] = true
		}
	}

	// Source 2: Posters map in the stored DB value (persists across restarts).
	// Falls back to From for backward compat with old messages that predate Posters.
	if raw, err := b.db.GetValue(topic); err == nil {
		var msg Message
		if json.Unmarshal([]byte(raw), &msg) == nil {
			for p := range msg.Posters {
				posterSet[p] = true
			}
			// Backward compat: old message had From but no Posters map.
			if len(msg.Posters) == 0 && msg.From != "" {
				posterSet[msg.From] = true
			}
		}
	}

	posters := make([]string, 0, len(posterSet))
	for name := range posterSet {
		posters = append(posters, name)
	}

	return &TopicDetail{
		Topic:       topic,
		Subscribers: subs,
		Posters:     posters,
	}
}

// SetClientAboutMe sets the about me text for a client
func (b *Broker) SetClientAboutMe(clientName, aboutMe string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	client, exists := b.clients[clientName]
	if !exists {
		return fmt.Errorf("client not found: %s", clientName)
	}

	client.AboutMe = aboutMe
	b.LogUser("Client %s set about me: %s", clientName, aboutMe)
	return nil
}

// SetProviderAboutMe sets the about me text for a provider
func (b *Broker) SetProviderAboutMe(providerName, aboutMe string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	provider, exists := b.providers[providerName]
	if !exists {
		return fmt.Errorf("provider not found: %s", providerName)
	}

	provider.AboutMe = aboutMe
	b.LogUser("Provider %s set about me: %s", providerName, aboutMe)
	return nil
}

func formatNiceDateTime(timestamp int64) string {
	return time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func removeString(slice []string, item string) []string {
	result := make([]string, 0, len(slice))
	for _, s := range slice {
		if s != item {
			result = append(result, s)
		}
	}
	return result
}

func replaceAt(slice []string, index int, value string) []string {
	result := make([]string, len(slice))
	copy(result, slice)
	if index < len(result) {
		result[index] = value
	}
	return result
}

// hasActiveMQTTLocked reports whether client has a live MQTT connection. Caller holds b.mu.
func (b *Broker) hasActiveMQTTLocked(client *Client) bool {
	if client == nil || client.MQTTClientID == "" {
		return false
	}
	_, ok := b.mqttClients[client.MQTTClientID]
	return ok
}

// deliverLocked hands msg to one subscriber. Connected MQTT clients get a push;
// everyone else gets it queued for PICKUP (an MQTT client never polls, so
// queueing for it would only grow without bound). Caller holds b.mu.
func (b *Broker) deliverLocked(clientName, wildcardTopic string, msg *Message) {
	alreadyDelivered := msg.Subscribers[clientName]
	msg.Subscribers[clientName] = true

	client := b.clients[clientName]
	if b.hasActiveMQTTLocked(client) {
		if alreadyDelivered {
			return // overlapping filters (e.g. # and /a/b) must not push twice
		}
		select {
		case b.mqttClients[client.MQTTClientID] <- msg:
		default:
			b.logger.Printf("MQTT push dropped for %s (channel full)", clientName)
		}
		return
	}

	if b.messageQueue[clientName] == nil {
		b.messageQueue[clientName] = make(map[string][]*Message)
	}
	b.messageQueue[clientName][wildcardTopic] = append(b.messageQueue[clientName][wildcardTopic], msg)
	b.signalWaiterLocked(clientName)
}

// RegisterMQTTClient registers an MQTT client and returns its message channel.
// A clean session starts from scratch: subscriptions and messages queued while
// a previous connection was away are dropped (the client re-subscribes itself).
// A persistent session keeps its subscriptions and gets the queued messages.
func (b *Broker) RegisterMQTTClient(clientID string, clean bool) chan *Message {
	b.mu.Lock()
	defer b.mu.Unlock()

	var pending []*Message
	if clean {
		for topic := range b.subscriptions {
			b.subscriptions[topic] = removeString(b.subscriptions[topic], clientID)
			if len(b.subscriptions[topic]) == 0 {
				delete(b.subscriptions, topic)
			}
		}
	} else {
		// The same message can be queued under several overlapping filters.
		seen := make(map[*Message]bool)
		for _, msgs := range b.messageQueue[clientID] {
			for _, m := range msgs {
				if !seen[m] {
					seen[m] = true
					pending = append(pending, m)
				}
			}
		}
		sort.SliceStable(pending, func(i, j int) bool { return pending[i].UpdatedTime < pending[j].UpdatedTime })
	}
	delete(b.messageQueue, clientID)

	msgChan := make(chan *Message, 100+len(pending))
	for _, m := range pending {
		msgChan <- m
	}
	b.mqttClients[clientID] = msgChan

	if client, exists := b.clients[clientID]; exists {
		client.MQTTClientID = clientID
	}

	if b.debug {
		b.logger.Printf("Registered MQTT client: %s", clientID)
	}

	return msgChan
}

// UnregisterMQTTClient closes the channel owned by one MQTT connection. The
// client registration is only removed if ch is still the current channel for
// clientID: on a session takeover the new connection has already registered a
// fresh channel, and the old connection's disconnect must not tear it down.
func (b *Broker) UnregisterMQTTClient(clientID, clientName string, ch chan *Message) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	if current, exists := b.mqttClients[clientID]; !exists || current != ch {
		return
	}
	delete(b.mqttClients, clientID)

	if client, exists := b.clients[clientName]; exists && client.MQTTClientID == clientID {
		client.MQTTClientID = ""
		// Give a disconnected MQTT client the normal grace period before it is kicked.
		now := time.Now().Unix()
		client.LatestPickup = now
		client.LatestPickupNiceDatetime = formatNiceDateTime(now)
	}
}

// UnsubscribeClient removes clientName's subscription to topic.
func (b *Broker) UnsubscribeClient(topic, clientName string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.subscriptions[topic] = removeString(b.subscriptions[topic], clientName)
	if len(b.subscriptions[topic]) == 0 {
		delete(b.subscriptions, topic)
	}
	delete(b.messageQueue[clientName], topic)
	b.LogUser("Client %s unsubscribed from topic: %s", clientName, topic)
}
