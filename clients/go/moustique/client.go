package moustique

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/google/uuid"
)

type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	ClientName string
	Username   string
	Password   string

	// Verbose styr per-meddelande-loggning (Published to, PutVal). Default false
	// så att högfrekvent publicering inte fyller stdout/loggfiler. Sätt till true
	// för felsökning. Subscribe/MQTT-connect-händelser loggas oavsett (sällsynta).
	Verbose bool

	mu        sync.Mutex
	callbacks map[string][]func(topic, message, from string)

	// MQTT support
	IP            string
	UseMQTT       bool
	MQTTPort      int
	mqttClient    mqtt.Client
	mqttConnected bool

	resubscribing atomic.Bool // PickupWait's background resubscribe is running
}

type message struct {
	Topic   string `json:"topic"`
	Message string `json:"message"`
	From    string `json:"from"`
}

// ValResult holds the full response from a GetVal call.
type ValResult struct {
	Topic               string
	Message             string
	From                string
	UpdatedTime         int64
	UpdatedNiceDateTime string
}

type valResponse struct {
	Topic               string `json:"topic"`
	Message             string `json:"message"`
	From                string `json:"from"`
	UpdatedTime         int64  `json:"updated_time"`
	UpdatedNiceDateTime string `json:"updated_nicedatetime"`
}

// New creates a new Moustique client
// Usage: New(ip, port, clientName, username, password, useMqtt, mqttPort, useTLS)
// All parameters after port are optional
// useMqtt should be "true" to enable MQTT, mqttPort defaults to "1883"
// useTLS should be "true" to use HTTPS instead of HTTP
func New(ip, port string, args ...string) *Client {
	clientName := "go-client"
	username := ""
	password := ""
	useMqtt := false
	mqttPort := 1883
	useTLS := false

	if len(args) > 0 && args[0] != "" {
		clientName = args[0]
	}
	if len(args) > 1 {
		username = args[1]
	}
	if len(args) > 2 {
		password = args[2]
	}
	if len(args) > 3 && args[3] == "true" {
		useMqtt = true
	}
	if len(args) > 4 && args[4] != "" {
		fmt.Sscanf(args[4], "%d", &mqttPort)
	}
	if len(args) > 5 && args[5] == "true" {
		useTLS = true
	}

	clientName += "-" + uuid.New().String()[:8]

	scheme := "http"
	if useTLS {
		scheme = "https"
	}

	client := &Client{
		BaseURL:    fmt.Sprintf("%s://%s:%s", scheme, ip, port),
		HTTPClient: &http.Client{Timeout: 10 * time.Second},
		ClientName: clientName,
		Username:   username,
		Password:   password,
		callbacks:  make(map[string][]func(topic, message, from string)),
		IP:         ip,
		UseMQTT:    useMqtt,
		MQTTPort:   mqttPort,
	}

	if useMqtt {
		client.initMQTT()
	}

	return client
}

func (c *Client) addAuth(payload url.Values) url.Values {
	if c.Username != "" && c.Password != "" {
		payload.Set("username", Enc(c.Username))
		payload.Set("password", Enc(c.Password))
	}
	return payload
}

func (c *Client) Publish(topic, message string) error {
	payload := c.addAuth(url.Values{
		"topic":                {Enc(topic)},
		"message":              {Enc(message)},
		"updated_time":         {Enc(fmt.Sprintf("%d", time.Now().Unix()))},
		"updated_nicedatetime": {Enc(NiceDateTime())},
		"from":                 {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/POST", payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("publish failed: %d %s", resp.StatusCode, string(body))
	}
	if c.Verbose {
		fmt.Printf("Published to %s\n", topic)
	}
	return nil
}

func (c *Client) PutVal(topic, value string) error {
	payload := c.addAuth(url.Values{
		"valname":              {Enc(topic)},
		"val":                  {Enc(value)},
		"updated_time":         {Enc(fmt.Sprintf("%d", time.Now().Unix()))},
		"updated_nicedatetime": {Enc(NiceDateTime())},
		"from":                 {Enc(c.ClientName)},
	})

	req, _ := http.NewRequest("PUT", c.BaseURL+"/PUTVAL", bytes.NewBufferString(payload.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != 308 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("putval failed: %d %s", resp.StatusCode, string(body))
	}
	if c.Verbose {
		fmt.Printf("PutVal %s = %s\n", topic, value)
	}
	return nil
}

func (c *Client) GetVal(topic string) (*ValResult, error) {
	payload := c.addAuth(url.Values{
		"topic":  {Enc(topic)},
		"client": {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/GETVAL", payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("not found: %s", topic)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("getval failed: %d %s", resp.StatusCode, string(body))
	}

	body, _ := io.ReadAll(resp.Body)
	decoded := Dec(string(body))

	var v valResponse
	if err := json.Unmarshal([]byte(decoded), &v); err != nil {
		return nil, fmt.Errorf("getval decode failed: %w", err)
	}
	return &ValResult{
		Topic:               v.Topic,
		Message:             v.Message,
		From:                v.From,
		UpdatedTime:         v.UpdatedTime,
		UpdatedNiceDateTime: v.UpdatedNiceDateTime,
	}, nil
}

// GetValString returns only the message value from a stored key.
func (c *Client) GetValString(topic string) (string, error) {
	result, err := c.GetVal(topic)
	if err != nil {
		return "", err
	}
	return result.Message, nil
}

// GetValsByRegex returns every stored topic whose key matches pattern (a Go
// regexp, matched against the topic string server-side), keyed by topic.
// Useful for enumerating a family of topics whose exact names aren't known
// up front — e.g. every "/mushroom/problem/<ID>/state" across all IDs a
// fleet has ever raised, regardless of which node/process raised each one.
func (c *Client) GetValsByRegex(pattern string) (map[string]*ValResult, error) {
	payload := c.addAuth(url.Values{
		"topic":  {Enc(pattern)},
		"client": {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/GETVALSBYREGEX", payload)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("getvalsbyregex failed: %d %s", resp.StatusCode, string(body))
	}

	body, _ := io.ReadAll(resp.Body)
	decoded := Dec(string(body))

	var raw map[string]valResponse
	if err := json.Unmarshal([]byte(decoded), &raw); err != nil {
		return nil, fmt.Errorf("getvalsbyregex decode failed: %w", err)
	}

	results := make(map[string]*ValResult, len(raw))
	for topic, v := range raw {
		results[topic] = &ValResult{
			Topic:               v.Topic,
			Message:             v.Message,
			From:                v.From,
			UpdatedTime:         v.UpdatedTime,
			UpdatedNiceDateTime: v.UpdatedNiceDateTime,
		}
	}
	return results, nil
}

type deleteResponse struct {
	Deleted int `json:"deleted"`
}

// Delete removes topic from the broker's retained storage — both the exact
// key and anything nested under "topic/", in one call. E.g. deleting
// "/mushroom/problem/JOB_FOO" also removes "/mushroom/problem/JOB_FOO/state",
// "/severity", "/title" etc. Returns how many stored entries were actually
// removed (0 if topic didn't exist — not an error).
func (c *Client) Delete(topic string) (int, error) {
	payload := c.addAuth(url.Values{
		"topic":  {Enc(topic)},
		"client": {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/DELETE", payload)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("delete failed: %d %s", resp.StatusCode, string(body))
	}

	body, _ := io.ReadAll(resp.Body)
	decoded := Dec(string(body))

	var v deleteResponse
	if err := json.Unmarshal([]byte(decoded), &v); err != nil {
		return 0, fmt.Errorf("delete decode failed: %w", err)
	}
	if c.Verbose {
		fmt.Printf("Deleted %d value(s) under %s\n", v.Deleted, topic)
	}
	return v.Deleted, nil
}

func (c *Client) Subscribe(topic string, callback func(topic, message, from string)) error {
	c.mu.Lock()
	c.callbacks[topic] = append(c.callbacks[topic], callback)
	c.mu.Unlock()

	if c.UseMQTT && c.mqttConnected {
		// MQTT subscription
		token := c.mqttClient.Subscribe(topic, 0, nil)
		token.Wait()
		if token.Error() != nil {
			fmt.Printf("MQTT subscribe failed, falling back to HTTP: %v\n", token.Error())
		} else {
			fmt.Printf("✓ Subscribed to %s via MQTT\n", topic)
			return nil
		}
	}

	// HTTP subscription
	payload := c.addAuth(url.Values{
		"topic":  {Enc(topic)},
		"client": {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/SUBSCRIBE", payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("subscribe failed: %d %s", resp.StatusCode, string(body))
	}

	fmt.Printf("%s subscribed to %s\n", c.ClientName, topic)
	return nil
}

func (c *Client) Pickup() error {
	payload := c.addAuth(url.Values{
		"client": {Enc(c.ClientName)},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/PICKUP", payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	decrypted := Dec(string(body))
	if decrypted == "" {
		return nil
	}

	// Parse JSON: map[string][]message
	var data map[string][]message
	if err := json.Unmarshal([]byte(decrypted), &data); err != nil {
		fmt.Println("Raw pickup data:", decrypted) // fallback
		return nil
	}

	// Handle system message: server restart
	if _, hasResubscribe := data["/server/action/resubscribe"]; hasResubscribe {
		fmt.Println("⚠️  Server restarted - re-subscribing to all topics...")
		c.Resubscribe()
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Deliver regular messages to callbacks
	for topic, msgs := range data {
		// Skip system messages
		if topic == "/server/action/resubscribe" {
			continue
		}

		for _, msg := range msgs {
			callbacks := c.callbacks[topic]
			for _, cb := range callbacks {
				cb(msg.Topic, msg.Message, msg.From)
			}
		}
	}
	return nil
}

// PickupWait is a long-poll Pickup: the server answers as soon as something
// is queued for this client, or with nothing after wait. Servers without
// long-poll (or with it switched off) ignore wait and answer at once, so the
// caller must not loop without its own minimum interval. Unlike Pickup it
// reports HTTP and decode errors, returns the number of messages delivered,
// and runs a server-requested resubscribe in the background (at most one at a
// time) so the call never takes much longer than wait. ctx cancels the wait.
func (c *Client) PickupWait(ctx context.Context, wait time.Duration) (int, error) {
	secs := int(wait / time.Second)
	if secs < 0 {
		secs = 0
	}
	payload := c.addAuth(url.Values{
		"client": {Enc(c.ClientName)},
		"wait":   {Enc(strconv.Itoa(secs))},
	})

	timeout := 10 * time.Second
	if c.HTTPClient != nil && c.HTTPClient.Timeout > 0 {
		timeout = c.HTTPClient.Timeout
	}
	hc := &http.Client{Timeout: time.Duration(secs)*time.Second + timeout}
	if c.HTTPClient != nil {
		hc.Transport = c.HTTPClient.Transport
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/PICKUP", strings.NewReader(payload.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("pickup read failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("pickup failed: %d %s", resp.StatusCode, string(body))
	}
	decrypted := Dec(string(body))
	if decrypted == "" {
		return 0, fmt.Errorf("pickup: empty or undecodable response")
	}
	var data map[string][]message
	if err := json.Unmarshal([]byte(decrypted), &data); err != nil {
		return 0, fmt.Errorf("pickup decode failed: %w", err)
	}

	if _, ok := data["/server/action/resubscribe"]; ok && c.resubscribing.CompareAndSwap(false, true) {
		fmt.Println("⚠️  Server asked for resubscribe - re-subscribing to all topics in the background...")
		go func() {
			defer c.resubscribing.Store(false)
			if err := c.renewSubscriptions(); err != nil {
				fmt.Printf("Resubscribe failed: %v\n", err)
			}
		}()
	}

	// Callbacks run without c.mu so they may call Subscribe etc.
	type delivery struct {
		cbs []func(topic, message, from string)
		msg message
	}
	var deliveries []delivery
	c.mu.Lock()
	for topic, msgs := range data {
		if topic == "/server/action/resubscribe" {
			continue
		}
		cbs := append([]func(string, string, string){}, c.callbacks[topic]...)
		for _, msg := range msgs {
			deliveries = append(deliveries, delivery{cbs, msg})
		}
	}
	c.mu.Unlock()
	for _, d := range deliveries {
		for _, cb := range d.cbs {
			cb(d.msg.Topic, d.msg.Message, d.msg.From)
		}
	}
	return len(deliveries), nil
}

// RenewSubscriptions re-sends SUBSCRIBE for every topic that has a callback,
// without adding callbacks, and reports failures (unlike Resubscribe). At most
// one renewal runs at a time, shared with PickupWait's background resubscribe:
// ran is false if another one was already running.
func (c *Client) RenewSubscriptions() (ran bool, err error) {
	if !c.resubscribing.CompareAndSwap(false, true) {
		return false, nil
	}
	defer c.resubscribing.Store(false)
	return true, c.renewSubscriptions()
}

func (c *Client) renewSubscriptions() error {
	c.mu.Lock()
	topics := make([]string, 0, len(c.callbacks))
	for topic := range c.callbacks {
		topics = append(topics, topic)
	}
	c.mu.Unlock()

	var errs []error
	for _, topic := range topics {
		if c.UseMQTT && c.mqttConnected {
			token := c.mqttClient.Subscribe(topic, 0, nil)
			token.Wait()
			if token.Error() != nil {
				errs = append(errs, fmt.Errorf("%s: %w", topic, token.Error()))
			}
			continue
		}
		payload := c.addAuth(url.Values{
			"topic":  {Enc(topic)},
			"client": {Enc(c.ClientName)},
		})
		resp, err := c.HTTPClient.PostForm(c.BaseURL+"/SUBSCRIBE", payload)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", topic, err))
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			errs = append(errs, fmt.Errorf("%s: status %d", topic, resp.StatusCode))
		}
	}
	return errors.Join(errs...)
}

func (c *Client) Resubscribe() {
	c.mu.Lock()
	topics := make([]string, 0, len(c.callbacks))
	for topic := range c.callbacks {
		topics = append(topics, topic)
	}
	c.mu.Unlock()

	for _, topic := range topics {
		if c.UseMQTT && c.mqttConnected {
			// MQTT resubscribe
			token := c.mqttClient.Subscribe(topic, 0, nil)
			token.Wait()
			if token.Error() != nil {
				fmt.Printf("Failed to resubscribe to '%s' via MQTT: %v\n", topic, token.Error())
			} else {
				fmt.Printf("✓ Re-subscribed to %s via MQTT\n", topic)
			}
		} else {
			// HTTP resubscribe
			payload := c.addAuth(url.Values{
				"topic":  {Enc(topic)},
				"client": {Enc(c.ClientName)},
			})

			resp, err := c.HTTPClient.PostForm(c.BaseURL+"/SUBSCRIBE", payload)
			if err != nil {
				fmt.Printf("Failed to resubscribe to '%s': %v\n", topic, err)
				continue
			}
			resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				fmt.Printf("✓ Re-subscribed to %s\n", topic)
			} else {
				fmt.Printf("Failed to resubscribe to '%s': status %d\n", topic, resp.StatusCode)
			}
		}
	}
}

// Stats returns the broker's STATS (request counters, long_poll, ...).
func (c *Client) Stats() (map[string]interface{}, error) {
	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/STATS", c.addAuth(url.Values{}))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("stats failed: %d %s", resp.StatusCode, string(body))
	}
	var stats map[string]interface{}
	if err := json.Unmarshal([]byte(Dec(string(body))), &stats); err != nil {
		return nil, fmt.Errorf("stats decode failed: %w", err)
	}
	return stats, nil
}

func (c *Client) GetClientName() string {
	return c.ClientName
}

// SetAboutMe sets the client's "AboutMe" description which can be viewed in the admin panel.
// This helps identify what this client does (e.g., "Cron job on server X that sends sensor data").
func (c *Client) SetAboutMe(aboutMe string) error {
	payload := c.addAuth(url.Values{
		"client":   {Enc(c.ClientName)},
		"about_me": {Enc(aboutMe)},
		"type":     {Enc("client")},
	})

	resp, err := c.HTTPClient.PostForm(c.BaseURL+"/SET_ABOUT_ME", payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("set_about_me failed: %d %s", resp.StatusCode, string(body))
	}
	return nil
}

// MQTT Support Methods

func (c *Client) initMQTT() {
	broker := fmt.Sprintf("tcp://%s:%d", c.IP, c.MQTTPort)
	opts := mqtt.NewClientOptions()
	opts.AddBroker(broker)
	opts.SetClientID(c.ClientName)
	opts.SetCleanSession(true)

	if c.Username != "" && c.Password != "" {
		opts.SetUsername(c.Username)
		opts.SetPassword(c.Password)
	}

	opts.SetOnConnectHandler(func(client mqtt.Client) {
		c.mqttConnected = true
		fmt.Printf("✓ Connected to MQTT broker at %s\n", broker)

		// Resubscribe to all topics
		c.mu.Lock()
		topics := make([]string, 0, len(c.callbacks))
		for topic := range c.callbacks {
			topics = append(topics, topic)
		}
		c.mu.Unlock()

		for _, topic := range topics {
			token := client.Subscribe(topic, 0, nil)
			token.Wait()
			if token.Error() == nil {
				fmt.Printf("✓ Subscribed to %s via MQTT\n", topic)
			}
		}
	})

	opts.SetConnectionLostHandler(func(client mqtt.Client, err error) {
		c.mqttConnected = false
		fmt.Printf("⚠️  MQTT connection lost: %v\n", err)
	})

	opts.SetDefaultPublishHandler(func(client mqtt.Client, msg mqtt.Message) {
		payloadStr := string(msg.Payload())
		var msgTopic, msgText, msgFrom string

		// Try to parse as JSON first (for compatibility)
		// If it fails, treat as plaintext (standard MQTT)
		var msgObj message
		if err := json.Unmarshal(msg.Payload(), &msgObj); err == nil && msgObj.Message != "" {
			// JSON format
			msgTopic = msgObj.Topic
			if msgTopic == "" {
				msgTopic = msg.Topic()
			}
			msgText = msgObj.Message
			msgFrom = msgObj.From
		} else {
			// Standard MQTT: plaintext payload
			msgTopic = msg.Topic()
			msgText = payloadStr
			msgFrom = ""
		}

		// Find matching callbacks
		c.mu.Lock()
		defer c.mu.Unlock()

		for subscribedTopic, callbacks := range c.callbacks {
			if c.topicMatches(subscribedTopic, msgTopic) {
				for _, callback := range callbacks {
					callback(msgTopic, msgText, msgFrom)
				}
			}
		}
	})

	c.mqttClient = mqtt.NewClient(opts)
	token := c.mqttClient.Connect()
	token.Wait()

	if token.Error() != nil {
		fmt.Printf("MQTT connection failed: %v\n", token.Error())
		fmt.Println("Falling back to HTTP mode")
		c.UseMQTT = false
	}
}

func (c *Client) topicMatches(pattern, topic string) bool {
	// Simple MQTT wildcard matching (+ for single level, # for multi-level)
	patternParts := strings.Split(pattern, "/")
	topicParts := strings.Split(topic, "/")

	if len(patternParts) > len(topicParts) && patternParts[len(patternParts)-1] != "#" {
		return false
	}

	for i, patternPart := range patternParts {
		if patternPart == "#" {
			return true // Match everything after
		}
		if i >= len(topicParts) {
			return false
		}
		if patternPart == "+" {
			continue // Match single level
		}
		if patternPart != topicParts[i] {
			return false
		}
	}

	return len(patternParts) == len(topicParts) || patternParts[len(patternParts)-1] == "#"
}

func (c *Client) Disconnect() {
	if c.mqttClient != nil && c.mqttConnected {
		c.mqttClient.Disconnect(250)
		c.mqttConnected = false
		fmt.Println("MQTT client disconnected")
	}
}
