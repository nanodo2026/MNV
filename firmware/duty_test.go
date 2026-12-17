package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nd-v26bx/mqttchannel"
)

// dutyTestSetup points the duty config at a temp file and restores the
// production path + off state afterwards.
func dutyTestSetup(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nanodo-duty.json")
	dutyConfigPath = path
	dutyCfg.Store(&dutyState{})
	t.Cleanup(func() {
		dutyConfigPath = "/mnt/UDISK/nanodo-duty.json"
		dutyCfg.Store(&dutyState{})
	})
	return path
}

// --- persistence ---

func TestDutyPersistAcrossRestart(t *testing.T) {
	path := dutyTestSetup(t)
	if err := applyDutyCommand(true, "gauge"); err != nil {
		t.Fatalf("applyDutyCommand: %v", err)
	}
	// The file on disk carries the state, owner-only.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read duty file: %v", err)
	}
	var saved dutyState
	if err := json.Unmarshal(b, &saved); err != nil || !saved.On || saved.Job != "gauge" {
		t.Fatalf("saved duty = %s err=%v, want on=true job=gauge", b, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("duty file mode = %v err=%v, want 0600", st.Mode().Perm(), err)
	}
	// Simulated restart: fresh memory, then boot load.
	dutyCfg.Store(&dutyState{})
	if dutyOn() {
		t.Fatal("duty on before load")
	}
	loadDuty()
	if on, job := dutySnapshot(); !on || job != "gauge" {
		t.Fatalf("after restart load on=%v job=%q, want true gauge", on, job)
	}
}

func TestDutyDefaultsOffWithoutFile(t *testing.T) {
	dutyTestSetup(t)
	loadDuty() // no file written yet
	if on, job := dutySnapshot(); on || job != "" {
		t.Fatalf("default duty on=%v job=%q, want off empty", on, job)
	}
}

func TestDutyEmptyJobKeepsAssignment(t *testing.T) {
	dutyTestSetup(t)
	if err := applyDutyCommand(true, "gauge"); err != nil {
		t.Fatal(err)
	}
	if err := applyDutyCommand(false, ""); err != nil {
		t.Fatal(err)
	}
	if on, job := dutySnapshot(); on || job != "gauge" {
		t.Fatalf("after close on=%v job=%q, want false gauge (job kept)", on, job)
	}
	if err := applyDutyCommand(true, ""); err != nil {
		t.Fatal(err)
	}
	if on, job := dutySnapshot(); !on || job != "gauge" {
		t.Fatalf("after reopen on=%v job=%q, want true gauge", on, job)
	}
}

// --- video gate (mirror of ARM) ---

func TestDutyBlocksVideoStarts(t *testing.T) {
	dutyTestSetup(t)
	for _, what := range []string{"start_mipi", "start_rtsp", "startRTSPVideoToWebRTC"} {
		if dutyBlocked(what) {
			t.Fatalf("%s blocked while duty off", what)
		}
	}
	if err := applyDutyCommand(true, "gauge"); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"start_mipi", "start_rtsp", "startRTSPVideoToWebRTC"} {
		if !dutyBlocked(what) {
			t.Fatalf("%s not blocked while on duty", what)
		}
	}
	if err := applyDutyCommand(false, ""); err != nil {
		t.Fatal(err)
	}
	if dutyBlocked("start_mipi") {
		t.Fatal("start_mipi still blocked after duty closed")
	}
}

// --- gauge gate ---

func TestGaugeReadDutyOffRejected(t *testing.T) {
	rig := gaugeTestSetup(t) // rig assigns duty on, job gauge
	dutyCfg.Store(&dutyState{On: false, Job: "gauge"})
	res := museGaugeRead(gaugeTestCalParams())
	if res["ok"] == true {
		t.Fatalf("gauge.read succeeded while off duty: %v", res)
	}
	errText, _ := res["error"].(string)
	if !strings.Contains(errText, "duty_off") {
		t.Fatalf("error = %q, want duty_off", errText)
	}
	for _, ev := range rig.events {
		if ev == "capture" {
			t.Fatal("capture ran despite duty_off rejection")
		}
	}
	if localComputeFlag.Load() {
		t.Fatal("local-compute flag set by a duty_off rejection")
	}
	// Duty back on: the same call reads.
	dutyCfg.Store(&dutyState{On: true, Job: "gauge"})
	res = museGaugeRead(gaugeTestCalParams())
	if res["ok"] != true {
		t.Fatalf("gauge.read failed while on duty: %v", res)
	}
}

// --- duty is Muse-managed (-25) ---
//
// frank's ruling (2026-12-14 21:41 EST): the web page's authority is
// lower than Muse's; duty set through Muse cannot be cancelled from
// the page — only Muse cancels it, because end users do not know
// what duty is and flipping it would scramble the job logic. MQTT
// set_duty is therefore rejected by ParseCommand as an unsupported
// command, and a page-shaped set_duty payload must leave the duty
// state and the persisted file untouched. (In -23/-24 the same
// payload flipped duty; these tests pin the -25 behavior.)

func TestSetDutyRejectedByParseCommand(t *testing.T) {
	path := dutyTestSetup(t)
	if err := applyDutyCommand(true, "gauge"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pagePayload := func(id, data string) []byte {
		return []byte(fmt.Sprintf(`{"commandId":%q,"type":"set_duty","expiresAt":%q,"data":%s}`,
			id, now.Add(30*time.Second).UTC().Format(time.RFC3339Nano), data))
	}
	// The old Duty Off / Duty On click payloads.
	for _, raw := range [][]byte{
		pagePayload("web-duty-off-1", `{"on":false}`),
		pagePayload("web-duty-on-1", `{"on":true,"job":"gauge"}`),
	} {
		if _, err := mqttchannel.ParseCommand(raw, false, now); err == nil {
			t.Fatalf("ParseCommand accepted set_duty payload %s, want rejection", raw)
		}
	}
	// Duty state and the persisted file are untouched.
	if on, job := dutySnapshot(); !on || job != "gauge" {
		t.Fatalf("duty after rejected set_duty on=%v job=%q, want true gauge", on, job)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"on":true`) {
		t.Fatalf("persisted file = %s err=%v, want on:true", b, err)
	}
}

// The Muse path still flips and persists: duty.set (museDutySet) is
// the one way duty changes in -25.
func TestDutySetDevicePathFlipsAndPersists(t *testing.T) {
	path := dutyTestSetup(t)
	res := museDutySet(map[string]any{"on": true, "job": "gauge"})
	if res["ok"] != true {
		t.Fatalf("duty.set on failed: %v", res)
	}
	if on, job := dutySnapshot(); !on || job != "gauge" {
		t.Fatalf("after duty.set on=%v job=%q, want true gauge", on, job)
	}
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"on":true`) {
		t.Fatalf("persisted file = %s err=%v, want on:true", b, err)
	}
	// Close duty over the same path; the job name is kept.
	res = museDutySet(map[string]any{"on": false})
	if res["ok"] != true {
		t.Fatalf("duty.set off failed: %v", res)
	}
	if dutyOn() {
		t.Fatal("duty still on after duty.set off")
	}
	b, err = os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), `"on":false`) || !strings.Contains(string(b), `"job":"gauge"`) {
		t.Fatalf("persisted file = %s err=%v, want on:false job:gauge", b, err)
	}
}

// --- telemetry + device commands ---

func TestTelemetryDutyAndLocalComputeFields(t *testing.T) {
	dutyTestSetup(t)
	if err := applyDutyCommand(true, "gauge"); err != nil {
		t.Fatal(err)
	}
	release, err := localComputeAcquire("gauge")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// The same map builders the MQTT snapshot uses.
	snap := map[string]any{
		"duty":          dutyTelemetryMap(),
		"local_compute": localComputeTelemetryMap(),
	}
	b, _ := json.Marshal(snap)
	var decoded map[string]map[string]any
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["duty"]["on"] != true || decoded["duty"]["job"] != "gauge" {
		t.Fatalf("telemetry duty = %v, want on=true job=gauge", decoded["duty"])
	}
	if decoded["local_compute"]["busy"] != true || decoded["local_compute"]["owner"] != "gauge" {
		t.Fatalf("telemetry local_compute = %v, want busy=true owner=gauge", decoded["local_compute"])
	}
}

func TestDutyDeviceCommands(t *testing.T) {
	dutyTestSetup(t)
	res := museDutySet(map[string]any{"on": true, "job": "gauge"})
	if res["ok"] != true {
		t.Fatalf("duty.set failed: %v", res)
	}
	payload, _ := res["payload"].(map[string]any)
	if payload["on"] != true || payload["job"] != "gauge" {
		t.Fatalf("duty.set payload = %v, want on=true job=gauge", payload)
	}
	if payload["local_compute_busy"] != false {
		t.Fatalf("local_compute_busy = %v, want false", payload["local_compute_busy"])
	}
	res = museDutySet(map[string]any{"on": false})
	payload, _ = res["payload"].(map[string]any)
	if payload["on"] != false || payload["job"] != "gauge" {
		t.Fatalf("duty.set off payload = %v, want on=false job=gauge", payload)
	}
	res = museDutyGet()
	payload, _ = res["payload"].(map[string]any)
	if payload["on"] != false {
		t.Fatalf("duty.get on = %v, want false", payload["on"])
	}
}
