// Package mqttchannel is independent of GPIO, video and WebRTC.
package mqttchannel

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type Config struct {
	Enabled          bool   `json:"enabled"`
	Broker           string `json:"broker"`
	Username         string `json:"username"`
	PasswordFile     string `json:"passwordFile"`
	CAFile           string `json:"caFile"`
	ServerName       string `json:"serverName,omitempty"`
	TelemetrySeconds int    `json:"telemetrySeconds"`
	SocketPath       string `json:"socketPath"`
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var validKind = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)

func ValidID(id string) bool { return validID.MatchString(id) }
func (c Config) Validate() error {
	u, e := url.Parse(c.Broker)
	if e != nil || u.Scheme != "ssl" || u.Hostname() == "" || u.Port() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return errors.New("broker must be ssl://hostname:port, without credentials")
	}
	if c.Username == "" || c.PasswordFile == "" {
		return errors.New("MQTT username and passwordFile required")
	}
	if c.TelemetrySeconds != 0 && (c.TelemetrySeconds < 5 || c.TelemetrySeconds > 3600) {
		return errors.New("telemetrySeconds must be 5..3600")
	}
	return nil
}

type Message struct {
	Version   int    `json:"version"`
	DeviceID  string `json:"deviceId"`
	RoomID    string `json:"roomId"`
	BootID    string `json:"bootId"`
	ID        string `json:"eventId"`
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	Data      any    `json:"data"`
}
type Command struct {
	ID        string          `json:"commandId"`
	Type      string          `json:"type"`
	ExpiresAt string          `json:"expiresAt"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// SetMotionData is the payload of a set_motion command. ThresholdPercent 0
// means "not set" and keeps the current threshold; otherwise it must be 1..80.
type SetMotionData struct {
	Armed            bool `json:"armed"`
	ThresholdPercent int  `json:"thresholdPercent"`
}

// RecordData is the payload of a record command: one board-local clip.
// RecordSeconds must be 1..300; Reason is only used in the clip file name.
type RecordData struct {
	RecordSeconds int    `json:"recordSeconds"`
	Reason        string `json:"reason"`
}

func ParseCommand(raw []byte, retained bool, now time.Time) (Command, error) {
	var c Command
	if retained || len(raw) > 4096 {
		return c, errors.New("retained or oversized command")
	}
	if e := json.Unmarshal(raw, &c); e != nil {
		return c, errors.New("invalid command JSON")
	}
	expiry, e := time.Parse(time.RFC3339Nano, c.ExpiresAt)
	if !validID.MatchString(c.ID) || e != nil || !expiry.After(now) || expiry.After(now.Add(60*time.Second)) {
		return c, errors.New("invalid command identity or expiry")
	}
	if c.Type != "request_status" && c.Type != "ping" && c.Type != "set_motion" && c.Type != "record" && c.Type != "delete_clips" {
		return c, errors.New("unsupported command")
	}
	if c.Type == "record" {
		var d RecordData
		if e := json.Unmarshal(c.Data, &d); e != nil {
			return c, errors.New("invalid record data")
		}
		if d.RecordSeconds < 1 || d.RecordSeconds > 300 {
			return c, errors.New("invalid record seconds")
		}
	}
	if c.Type == "set_motion" && len(c.Data) > 0 {
		var d SetMotionData
		if e := json.Unmarshal(c.Data, &d); e != nil {
			return c, errors.New("invalid set_motion data")
		}
		if d.ThresholdPercent != 0 && (d.ThresholdPercent < 1 || d.ThresholdPercent > 80) {
			return c, errors.New("invalid motion threshold")
		}
	}
	return c, nil
}

type queued struct {
	suffix   string
	payload  []byte
	retained bool
}
type Channel struct {
	cfg        Config
	id, bootID string
	client     mqtt.Client
	queue      chan queued
	connected  chan struct{}
	snapshot   func() any
	mu         sync.Mutex
	seen       map[string]time.Time
	onCommand  func(Command)
}

func randomID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic("system random unavailable")
	}
	return hex.EncodeToString(b[:])
}
func New(cfg Config, id string, snapshot func() any) (*Channel, error) {
	if !ValidID(id) {
		return nil, errors.New("invalid device ID")
	}
	if e := cfg.Validate(); e != nil {
		return nil, e
	}
	st, e := os.Stat(cfg.PasswordFile)
	if e != nil {
		return nil, errors.New("cannot stat MQTT password file")
	}
	if st.Mode().Perm()&0077 != 0 && os.PathSeparator == '/' {
		return nil, errors.New("MQTT password file must be owner-only")
	}
	password, e := os.ReadFile(cfg.PasswordFile)
	if e != nil || len(password) == 0 {
		return nil, errors.New("cannot read MQTT password file")
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.ServerName}
	if cfg.CAFile != "" {
		b, e := os.ReadFile(cfg.CAFile)
		if e != nil {
			return nil, errors.New("cannot read MQTT CA")
		}
		p := x509.NewCertPool()
		if !p.AppendCertsFromPEM(b) {
			return nil, errors.New("invalid MQTT CA")
		}
		tc.RootCAs = p
	}
	ch := &Channel{cfg: cfg, id: id, bootID: randomID(), queue: make(chan queued, 32), connected: make(chan struct{}, 1), snapshot: snapshot, seen: make(map[string]time.Time)}
	opts := mqtt.NewClientOptions().AddBroker(cfg.Broker).SetClientID("nd-" + id).SetUsername(cfg.Username).SetPassword(strings.TrimSpace(string(password))).SetTLSConfig(tc)
	opts.SetProtocolVersion(4).SetCleanSession(true).SetAutoReconnect(true).SetConnectRetry(false).SetConnectTimeout(8 * time.Second).SetKeepAlive(30 * time.Second).SetPingTimeout(8 * time.Second).SetMaxReconnectInterval(30 * time.Second).SetWriteTimeout(5 * time.Second).SetMessageChannelDepth(16)
	will, _ := json.Marshal(ch.message("state", map[string]any{"online": false, "reason": "connection_lost"}, 0))
	opts.SetWill(ch.topic("state"), string(will), 1, true)
	opts.SetOnConnectHandler(func(c mqtt.Client) {
		select {
		case ch.connected <- struct{}{}:
		default:
		}
	})
	ch.client = mqtt.NewClient(opts)
	return ch, nil
}

// SetCommandHandler installs an optional callback for accepted commands.
// It runs on the MQTT message goroutine after dedup and must not block.
// This package itself performs no shell, camera, GPIO, motion or firmware
// operations; the callback is the only way a command reaches the program.
func (c *Channel) SetCommandHandler(h func(Command)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onCommand = h
}

// Connected reports the current established MQTT transport for device status.
func (c *Channel) Connected() bool { return c.client != nil && c.client.IsConnectionOpen() }

func (c *Channel) topic(suffix string) string { return "nanodo/v1/devices/" + c.id + "/" + suffix }
func (c *Channel) message(kind string, data any, ttl time.Duration) Message {
	now := time.Now().UTC()
	m := Message{Version: 1, DeviceID: c.id, RoomID: c.id + ".rtc", BootID: c.bootID, ID: randomID(), Type: kind, Timestamp: now.Format(time.RFC3339Nano), Data: data}
	if ttl > 0 {
		m.ExpiresAt = now.Add(ttl).Format(time.RFC3339Nano)
	}
	return m
}
func (c *Channel) enqueue(suffix, kind string, data any, retained bool, ttl time.Duration) error {
	b, e := json.Marshal(c.message(kind, data, ttl))
	if e != nil {
		return e
	}
	if len(b) > 8192 {
		return errors.New("MQTT payload exceeds 8 KiB")
	}
	select {
	case c.queue <- queued{suffix, b, retained}:
		return nil
	default:
		return errors.New("MQTT queue full")
	}
}

// Event is nonblocking. Offline events are rejected, not replayed as fresh alarms.
func (c *Channel) Event(kind string, data any) error {
	if !validKind.MatchString(kind) {
		return errors.New("invalid event type")
	}
	if !c.client.IsConnectionOpen() {
		return errors.New("MQTT offline")
	}
	return c.enqueue("events", kind, data, false, 30*time.Second)
}
func (c *Channel) Sensor(values map[string]float64) error {
	if len(values) > 32 {
		return errors.New("too many sensor values")
	}
	if !c.client.IsConnectionOpen() {
		return errors.New("MQTT offline")
	}
	return c.enqueue("telemetry", "sensors", values, false, 30*time.Second)
}

// ReportStatus queues a fresh full snapshot after a local input changes.
func (c *Channel) ReportStatus() error {
	if !c.client.IsConnectionOpen() {
		return errors.New("MQTT offline")
	}
	return c.enqueue("telemetry", "telemetry", c.snapshot(), false, 30*time.Second)
}
func (c *Channel) handleCommand(_ mqtt.Client, m mqtt.Message) {
	cmd, e := ParseCommand(m.Payload(), m.Retained(), time.Now())
	if e != nil {
		return
	}
	c.mu.Lock()
	now := time.Now()
	for k, t := range c.seen {
		if now.Sub(t) > 2*time.Minute {
			delete(c.seen, k)
		}
	}
	_, duplicate := c.seen[cmd.ID]
	if len(c.seen) >= 256 && !duplicate {
		c.mu.Unlock()
		return
	}
	if !duplicate {
		c.seen[cmd.ID] = now
	}
	handler := c.onCommand
	c.mu.Unlock()
	if duplicate {
		return
	}
	if handler != nil {
		handler(cmd)
	}
	_ = c.enqueue("acks", "command_ack", map[string]any{"commandId": cmd.ID, "commandType": cmd.Type, "status": "ok"}, false, 30*time.Second)
	_ = c.enqueue("telemetry", "telemetry", c.snapshot(), false, 30*time.Second)
}
func (c *Channel) publish(q queued) error {
	if !c.client.IsConnectionOpen() {
		return errors.New("offline")
	}
	t := c.client.Publish(c.topic(q.suffix), 1, q.retained, q.payload)
	if !t.WaitTimeout(6 * time.Second) {
		return errors.New("publish timeout")
	}
	return t.Error()
}
func (c *Channel) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		t := c.client.Connect()
		if t.WaitTimeout(10*time.Second) && t.Error() == nil {
			break
		}
		select {
		case <-ctx.Done():
			c.client.Disconnect(100)
			return nil
		case <-time.After(5 * time.Second):
		}
	}
	defer c.client.Disconnect(250)
	interval := c.cfg.TelemetrySeconds
	if interval == 0 {
		interval = 10
	}
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			b, _ := json.Marshal(c.message("state", map[string]any{"online": false, "reason": "shutdown"}, 0))
			_ = c.publish(queued{"state", b, true})
			return nil
		case <-c.connected:
			t := c.client.Subscribe(c.topic("commands"), 1, c.handleCommand)
			if !t.WaitTimeout(6*time.Second) || t.Error() != nil {
				return errors.New("MQTT command subscription failed")
			}
			b, _ := json.Marshal(c.message("state", map[string]any{"online": true}, 0))
			if e := c.publish(queued{"state", b, true}); e != nil {
				return fmt.Errorf("online publish failed")
			}
			_ = c.enqueue("telemetry", "telemetry", c.snapshot(), false, 30*time.Second)
		case q := <-c.queue:
			// Drop expired queued events after a transient outage.
			var m Message
			if json.Unmarshal(q.payload, &m) == nil && m.ExpiresAt != "" {
				t, _ := time.Parse(time.RFC3339Nano, m.ExpiresAt)
				if !t.After(time.Now()) {
					continue
				}
			}
			_ = c.publish(q)
		case <-ticker.C:
			if c.client.IsConnectionOpen() {
				_ = c.enqueue("telemetry", "telemetry", c.snapshot(), false, 30*time.Second)
			}
		}
	}
}
