package main

// Local-compute task flag (frank, 2026-12-14).
//
// Heavy on-board compute tasks run ONE at a time on this 54 MB board:
// gauge reading, NPU inference and local image detection must never
// overlap WebRTC streaming, or memory wedges. The rule is an explicit
// flag, not an implicit lock:
//
//   - a compute task SETS the flag before it starts work;
//   - while the flag is set, WebRTC video starts (start_mipi /
//     start_rtsp / video pipeline starts) are rejected task_busy;
//   - the flag CLEARS only after the task's result file is saved.
//
// Signaling, MQTT and the Muse device link stay up while the flag is
// set, so franky can always reach the board; only video pipelines are
// blocked. Every acquire, reject and release is logged with the owner
// name. Future detectors plug in by calling localComputeAcquire with
// their own owner name ("gauge", "npu", "detect", ...) — no task may
// invent its own lock.

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

// localComputeFlag is THE flag: true while a local compute task owns
// the board. WebRTC start paths check it before starting any video
// pipeline.
var localComputeFlag atomic.Bool

var localComputeMu sync.Mutex
var localComputeOwner string
var localComputeSince time.Time

var errLocalComputeBusy = errors.New("task_busy")

// localComputeAcquire sets the flag for owner. It returns a release
// function, or an error wrapping errLocalComputeBusy naming the
// current holder. It never queues and never preempts: a second task
// is rejected immediately.
func localComputeAcquire(owner string) (func(), error) {
	if !localComputeFlag.CompareAndSwap(false, true) {
		localComputeMu.Lock()
		cur := localComputeOwner
		since := localComputeSince
		localComputeMu.Unlock()
		log.Printf("LOCALCOMPUTE: flag busy, %s rejected (held by %s for %s)",
			owner, cur, time.Since(since).Round(time.Millisecond))
		return nil, fmt.Errorf("%w: local compute flag held by %s", errLocalComputeBusy, cur)
	}
	localComputeMu.Lock()
	localComputeOwner = owner
	localComputeSince = time.Now()
	localComputeMu.Unlock()
	log.Printf("LOCALCOMPUTE: flag SET owner=%s — WebRTC video starts blocked until the task saves its result and releases", owner)
	released := false
	return func() {
		if released {
			return
		}
		released = true
		localComputeMu.Lock()
		held := time.Since(localComputeSince)
		localComputeOwner = ""
		localComputeMu.Unlock()
		localComputeFlag.Store(false)
		log.Printf("LOCALCOMPUTE: flag CLEARED owner=%s after %s — WebRTC allowed again",
			owner, held.Round(time.Millisecond))
	}, nil
}

// localComputeBlocked reports whether a WebRTC video start must be
// rejected right now, logging the rejection with the flag owner.
// Video start paths call this before touching the camera or the
// stream.
func localComputeBlocked(what string) bool {
	if !localComputeFlag.Load() {
		return false
	}
	localComputeMu.Lock()
	owner := localComputeOwner
	localComputeMu.Unlock()
	log.Printf("LOCALCOMPUTE: %s rejected task_busy — local compute flag held by %s", what, owner)
	return true
}

// localComputeState reports the flag for device.health so franky can
// verify the mutual exclusion from outside.
func localComputeState() (busy bool, owner string, held time.Duration) {
	if !localComputeFlag.Load() {
		return false, "", 0
	}
	localComputeMu.Lock()
	defer localComputeMu.Unlock()
	return true, localComputeOwner, time.Since(localComputeSince)
}

// localComputeTelemetryMap is the local_compute block of the MQTT
// telemetry snapshot, so the web page and Fleet can see a compute
// task holding the board without a device-link round trip.
func localComputeTelemetryMap() map[string]any {
	busy, owner, _ := localComputeState()
	return map[string]any{"busy": busy, "owner": owner}
}
