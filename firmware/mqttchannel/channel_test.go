package mqttchannel

import (
	"encoding/json"
	"testing"
	"time"
)

func TestConfigRejectsInsecureAndEmbeddedCredentials(t *testing.T) {
	for _, b := range []string{"tcp://example.com:1883", "ssl://user:secret@example.com:8883", "ssl://example.com:8883/?token=x", "ssl://"} {
		c := Config{Broker: b, Username: "u", PasswordFile: "p"}
		if c.Validate() == nil {
			t.Fatal("accepted invalid broker")
		}
	}
	c := Config{Broker: "ssl://mqtt.example.com:8883", Username: "u", PasswordFile: "p"}
	if e := c.Validate(); e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"../other", "a/commands", "+", "#", ""} {
		if ValidID(id) {
			t.Fatal("topic injection accepted")
		}
	}
}
func TestCommandBoundary(t *testing.T) {
	now := time.Now()
	c := Command{ID: "id-123", Type: "ping", ExpiresAt: now.Add(20 * time.Second).UTC().Format(time.RFC3339Nano)}
	b, _ := json.Marshal(c)
	if _, e := ParseCommand(b, false, now); e != nil {
		t.Fatal(e)
	}
	if _, e := ParseCommand(b, true, now); e == nil {
		t.Fatal("retained accepted")
	}
	if _, e := ParseCommand(b, false, now.Add(time.Minute)); e == nil {
		t.Fatal("expired accepted")
	}
	c.Type = "move_forward"
	b, _ = json.Marshal(c)
	if _, e := ParseCommand(b, false, now); e == nil {
		t.Fatal("actuation accepted")
	}
	c.Type = "request_status"
	c.ExpiresAt = now.Add(time.Hour).Format(time.RFC3339Nano)
	b, _ = json.Marshal(c)
	if _, e := ParseCommand(b, false, now); e == nil {
		t.Fatal("long expiry accepted")
	}
}

// Duty is Muse-managed (-25, frank 2026-12-14): the web page's
// authority is lower than Muse's, so MQTT set_duty is not a command
// at all — ParseCommand rejects it as unsupported and duty changes
// only through the duty.set device command.
func TestParseCommandRejectsSetDuty(t *testing.T) {
	now := time.Now()
	for _, data := range []string{`{"on":false}`, `{"on":true,"job":"gauge"}`, `{"on":"yes"}`} {
		raw := []byte(`{"commandId":"web-duty-1","type":"set_duty","expiresAt":"` +
			now.Add(30*time.Second).UTC().Format(time.RFC3339Nano) + `","data":` + data + `}`)
		if _, e := ParseCommand(raw, false, now); e == nil {
			t.Fatalf("set_duty %s accepted, want rejection", data)
		}
	}
}
