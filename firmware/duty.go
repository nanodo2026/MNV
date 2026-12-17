package main

// ON DUTY state (frank, 2026-12-14).
//
// A board with an assigned job (gauge reading every 10 min, a sentry
// watch, ...) is ON DUTY, and ON DUTY is the same level as ARM:
//
//   - while duty is on, WebRTC video starts (start_mipi / start_rtsp /
//     push starts) are rejected on_duty, exactly as the armed state
//     keeps Connect greyed on the web page;
//   - to watch video duty is closed first — by Muse only, through
//     duty.set over the device link. Duty is Muse-managed (-25): the
//     web page shows the duty badge read-only and cannot change it,
//     because the page's authority is lower than Muse's and end
//     users do not know what duty is; a user flipping it would
//     scramble the job logic. The user asks Muse, Muse closes duty,
//     then Connect works — the same way Disarm comes before Connect;
//   - the job itself only runs while duty is on: gauge.read is rejected
//     duty_off while duty is off, so a closed duty cleanly suspends the
//     scheduled work instead of failing it.
//
// Duty is separate from the local-compute flag (task_arbiter.go): duty
// is the standing assignment, the flag is the moment a compute task is
// actually running. Duty persists in /mnt/UDISK/nanodo-duty.json and
// survives restarts; the flag never persists.

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
)

// dutyConfigPath is a var so tests can point it at a temp dir, the
// same way gaugeCalPath is overridden in gauge_read_test.go.
var dutyConfigPath = "/mnt/UDISK/nanodo-duty.json"

type dutyState struct {
	On  bool   `json:"on"`
	Job string `json:"job"`
}

var dutyCfg atomic.Pointer[dutyState]

func init() {
	dutyCfg.Store(&dutyState{})
	loadDuty()
}

// loadDuty reads the persisted duty state into memory. A missing or
// unreadable file leaves duty off with no job: a board must never
// come up on duty by accident.
func loadDuty() {
	b, err := os.ReadFile(dutyConfigPath)
	if err != nil {
		return
	}
	var d dutyState
	if json.Unmarshal(b, &d) == nil {
		dutyCfg.Store(&d)
		log.Printf("DUTY: loaded on=%v job=%q", d.On, d.Job)
	}
}

// dutySnapshot reports the current duty state.
func dutySnapshot() (on bool, job string) {
	d := dutyCfg.Load()
	if d == nil {
		return false, ""
	}
	return d.On, d.Job
}

func dutyOn() bool {
	on, _ := dutySnapshot()
	return on
}

// applyDutyCommand is the single path every duty change takes: the
// duty.set device command (Muse's path, the only production caller
// since -25 removed MQTT set_duty) and tests land here. It persists
// the new state, publishes it, and pushes a fresh telemetry snapshot
// so the web page badge flips at once. An empty job keeps the
// previously assigned job name, so turning duty back on resumes the
// same job. It never blocks: the telemetry report is a nonblocking
// queue push.
func applyDutyCommand(on bool, job string) error {
	_, prevJob := dutySnapshot()
	if job == "" {
		job = prevJob
	}
	d := &dutyState{On: on, Job: job}
	b, _ := json.Marshal(d)
	if err := os.MkdirAll(filepath.Dir(dutyConfigPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dutyConfigPath, b, 0600); err != nil {
		return err
	}
	dutyCfg.Store(d)
	log.Printf("DUTY: on=%v job=%q", on, job)
	reportMQTTInputState()
	return nil
}

// dutyBlocked reports whether a WebRTC video start must be rejected
// because the board is on duty, logging the rejection with the job
// name. Video start paths call this beside localComputeBlocked.
func dutyBlocked(what string) bool {
	on, job := dutySnapshot()
	if !on {
		return false
	}
	log.Printf("DUTY: %s rejected on_duty — board is on duty (job=%q); turn duty off to connect", what, job)
	return true
}

// dutyTelemetryMap is the duty block of the MQTT telemetry snapshot;
// the web page badge and Fleet read it from there.
func dutyTelemetryMap() map[string]any {
	on, job := dutySnapshot()
	return map[string]any{"on": on, "job": job}
}

// museDutySet is the duty.set device command: assign or close the
// board's duty. Closing duty suspends the job (gauge.read answers
// duty_off) and frees video Connect; opening it resumes both gates.
func museDutySet(params map[string]any) map[string]any {
	on, _ := params["on"].(bool)
	job, _ := params["job"].(string)
	if err := applyDutyCommand(on, job); err != nil {
		return museErr("duty: save duty state failed: " + err.Error())
	}
	return museDutyGet()
}

// museDutyGet is the duty.get device command.
func museDutyGet() map[string]any {
	on, job := dutySnapshot()
	busy, owner, _ := localComputeState()
	log.Printf("MUSELINK: duty.get -> on=%v job=%q", on, job)
	return museOK(map[string]any{
		"on":                 on,
		"job":                job,
		"local_compute_busy": busy,
		"owner":              owner,
	})
}
