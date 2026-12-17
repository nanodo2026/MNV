package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"nd-v26bx/boundedlog"
	"nd-v26bx/motion"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type motionSettings struct {
	Enabled          bool    `json:"enabled"`
	ThresholdPercent float64 `json:"thresholdPercent"`
}

var motionDetectorEnabled atomic.Bool

// motionArmed is the MQTT set_motion switch. It defaults to false: the board
// must NOT auto-detect after power-on. Only a set_motion command (armed=true)
// opens it; armed=false closes it again. motionDetectorEnabled mirrors it;
// every video request goes through startMotionVideo, so the camera always
// switches through the single managed owner.
var motionArmed atomic.Bool

// motionThresholdPercent is the detection threshold (1..80). It is set once
// from mqtt.json at boot and may be overridden by a set_motion command.
var motionThresholdPercent atomic.Int64

var motionLoopMu sync.Mutex
var motionLoopRunning bool

func startMotionDetector(raw []byte) {
	var c struct {
		Motion motionSettings `json:"motion"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return
	}
	threshold := c.Motion.ThresholdPercent
	if threshold == 0 {
		threshold = 10
	}
	if threshold < 1 || threshold > 80 {
		log.Println("MOTION: invalid threshold")
		return
	}
	motionThresholdPercent.Store(int64(threshold))
	// Motion stays OFF by default (motionArmed false). It starts only when an
	// MQTT set_motion command arms it; see applyMotionCommand. The mqtt.json
	// motion.enabled flag no longer auto-starts detection on boot.
}

// applyMotionCommand opens or closes the motion switch from an MQTT set_motion
// command. thresholdPercent 0 keeps the current threshold. It never blocks.
func applyMotionCommand(armed bool, thresholdPercent int) {
	if thresholdPercent < 1 || thresholdPercent > 80 {
		thresholdPercent = int(motionThresholdPercent.Load())
		if thresholdPercent == 0 {
			thresholdPercent = 10
		}
	} else {
		motionThresholdPercent.Store(int64(thresholdPercent))
	}
	if armed {
		if motionArmed.Swap(true) {
			log.Printf("MOTION: already armed, threshold=%d%%", thresholdPercent)
			return
		}
		motionDetectorEnabled.Store(true)
		motionLoopMu.Lock()
		if !motionLoopRunning {
			motionLoopRunning = true
			go func() {
				motionLoop(float64(motionThresholdPercent.Load()))
				motionLoopMu.Lock()
				motionLoopRunning = false
				motionLoopMu.Unlock()
			}()
		}
		motionLoopMu.Unlock()
		log.Printf("MOTION: armed by MQTT set_motion, threshold=%d%%", thresholdPercent)
		playArmVoice(true)
		return
	}
	if !motionArmed.Swap(false) {
		return
	}
	motionDetectorEnabled.Store(false)
	_ = stopMotionDecoder()
	if _, on := rtspMode(); !on {
		_ = stopDetectionCamera()
	}
	writeMotionState("disarmed", 0, 0, float64(thresholdPercent))
	log.Println("MOTION: disarmed by MQTT set_motion")
	playArmVoice(false)
}
func writeMotionState(state string, frames int, percent, threshold float64) {
	_ = os.MkdirAll("/tmp/nanodo-mqtt", 0700)
	profile, driverFPS := motionCaptureProfile()
	src := "mipi"
	mode := profile.name
	capW, capH := profile.width, profile.height
	if _, on := rtspMode(); on {
		src = "rtsp"
		mode = "rtsp"
		capW, capH = 0, 0
	}
	b, _ := json.Marshal(map[string]any{"state": state, "frames": frames, "motionPercent": percent, "thresholdPercent": threshold, "width": 240, "height": 160, "analysisFPS": 2, "cameraFPS": driverFPS, "requestedCameraFPS": profile.fps, "captureWidth": capW, "captureHeight": capH, "cameraMode": mode, "source": src, "at": time.Now().UTC().Format(time.RFC3339Nano)})
	_ = os.WriteFile("/tmp/nanodo-mqtt/motion.json.tmp", b, 0600)
	_ = os.Rename("/tmp/nanodo-mqtt/motion.json.tmp", "/tmp/nanodo-mqtt/motion.json")
}
func existingMIPI() bool {
	entries, e := os.ReadDir("/proc")
	if e != nil {
		return false
	}
	for _, p := range entries {
		b, e := os.ReadFile(filepath.Join("/proc", p.Name(), "cmdline"))
		if e == nil && len(b) > 0 && filepath.Base(strings.Split(string(b), "\x00")[0]) == "tinyvisionIpcV1" {
			return true
		}
	}
	return false
}
func ensureMotionCamera() error {
	return switchMotionCamera(detectionCapture)
}
func motionLoop(threshold float64) {
	detector := motion.New()
	detector.Threshold = threshold
	var lastAlert time.Time
	var pendingUntil time.Time
	for {
		threshold = float64(motionThresholdPercent.Load())
		if !motionArmed.Load() {
			pendingUntil = time.Time{}
			if _, on := rtspMode(); !on {
				_ = stopDetectionCamera()
			}
			writeMotionState("disarmed", 0, 0, threshold)
			time.Sleep(time.Second)
			continue
		}
		if videoTransportActive.Load() {
			pendingUntil = time.Time{}
			if _, on := rtspMode(); !on {
				_ = stopDetectionCamera()
			}
			writeMotionState("paused_for_video", 0, 0, threshold)
			time.Sleep(time.Second)
			continue
		}
		if localComputeFlag.Load() {
			pendingUntil = time.Time{}
			if _, on := rtspMode(); !on {
				_ = stopDetectionCamera()
			}
			writeMotionState("paused_for_local_compute", 0, 0, threshold)
			time.Sleep(time.Second)
			continue
		}
		if mqttAppConnected.Load() {
			pendingUntil = time.Time{}
			if _, on := rtspMode(); !on {
				_ = stopDetectionCamera()
			}
			writeMotionState("paused_for_webrtc", 0, 0, threshold)
			time.Sleep(time.Second)
			continue
		}
		if time.Now().Before(pendingUntil) || recordingHoldActive() {
			writeMotionState("waiting_for_webrtc", 0, 0, threshold)
			time.Sleep(250 * time.Millisecond)
			continue
		}
		inputURL := clipSourceURL
		rtspURL, rtspOn := rtspMode()
		if rtspOn {
			inputURL = rtspURL
			if !waitRTSPHost(rtspURL) {
				writeMotionState("waiting_rtsp", 0, 0, threshold)
				time.Sleep(3 * time.Second)
				continue
			}
		} else {
			if e := ensureMotionCamera(); e != nil {
				log.Printf("MOTION: camera start failed: %v", e)
				writeMotionState("camera_start_failed", 0, 0, threshold)
				time.Sleep(5 * time.Second)
				continue
			}
			ready := false
			for i := 0; i < 20; i++ {
				c, e := net.DialTimeout("tcp", "127.0.0.1:554", 300*time.Millisecond)
				if e == nil {
					c.Close()
					ready = true
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if !ready {
				writeMotionState("waiting_camera_rtsp", 0, 0, threshold)
				time.Sleep(3 * time.Second)
				continue
			}
		}
		// Return unused Go heap pages before starting the memory-heavy decoder.
		debug.FreeOSMemory()
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, "/usr/bin/ffmpeg", "-hide_banner", "-loglevel", "error", "-threads", "1", "-filter_threads", "1", "-rtsp_transport", "tcp", "-i", inputURL, "-an", "-vf", "scale=240:160,fps=2", "-pix_fmt", "gray", "-threads", "1", "-f", "rawvideo", "pipe:1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		stdout, e := cmd.StdoutPipe()
		if e != nil {
			cancel()
			time.Sleep(3 * time.Second)
			continue
		}
		cmd.Stderr = boundedlog.New("motion-ffmpeg.log")
		task := registerMotionDecoder(cancel)
		if task == nil {
			stdout.Close()
			cancel()
			continue
		}
		if e = cmd.Start(); e != nil {
			cancel()
			task.finish()
			writeMotionState("decoder_start_failed", 0, 0, threshold)
			time.Sleep(5 * time.Second)
			continue
		}
		var lastFrame atomic.Int64
		var frameTimeout atomic.Bool
		lastFrame.Store(time.Now().UnixNano())
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-task.done:
					return
				case <-ticker.C:
					if !motionArmed.Load() {
						cancel()
						return
					}
					if videoTransportActive.Load() {
						cancel()
						return
					}
					if mqttAppConnected.Load() {
						cancel()
						return
					}
					if u, on := rtspMode(); on != rtspOn || (on && u != inputURL) {
						cancel()
						return
					}
					if time.Since(time.Unix(0, lastFrame.Load())) > 12*time.Second {
						frameTimeout.Store(true)
						cancel()
						return
					}
				}
			}
		}()
		detector.Reset()
		frame := make([]byte, 240*160)
		frames := 0
		var lastAnalysis time.Time
		for {
			if _, e = io.ReadFull(stdout, frame); e != nil {
				break
			}
			now := time.Now()
			lastFrame.Store(now.UnixNano())
			if !lastAnalysis.IsZero() && now.Sub(lastAnalysis) < 500*time.Millisecond {
				continue
			}
			lastAnalysis = now
			frames++
			percent, trigger := detector.Observe(frame, now)
			state := "armed"
			if frames <= 5 {
				state = "warming_up"
			}
			if trigger {
				if lastAlert.IsZero() || now.Sub(lastAlert) >= detector.Cooldown {
					lastAlert = now
					playAudio("/home/res/audio/detected-object.wav")
				}
				if PublishMQTTEvent("mipi_motion", map[string]any{"motionPercent": percent, "thresholdPercent": threshold, "consecutiveFrames": 2, "analysisFPS": 2, "source": rtspSourceName(), "synthetic": false}) == nil {
					detector.Commit(now)
					state = "event_sent"
					log.Printf("MOTION: %.1f%% changed; MQTT event queued", percent)
					pendingUntil = now.Add(30 * time.Second)
					// Board-local clip: the recorder switches the camera to the
					// 640x480 video profile for the clip and switches it back
					// afterwards. No WebRTC session is opened here.
					if name, e := startClipRecording(10, "motion"); e != nil {
						log.Printf("MOTION: local clip failed: %v", e)
					} else {
						log.Printf("MOTION: local clip started %s", name)
					}
				}
			}
			if frames%2 == 0 || trigger {
				writeMotionState(state, frames, percent, threshold)
			}
			if (!pendingUntil.IsZero() && now.Before(pendingUntil)) || recordingHoldActive() {
				// Keep the decoder connected while the clip records: the
				// recorder pulls the same RTSP stream from tinyvision,
				// and tinyvision exits when its last RTSP client leaves.
				if !recordingActive() {
					break
				}
			}
		}
		cancel()
		waitErr := cmd.Wait()
		task.finish()
		reason := "stream_ended"
		if !motionArmed.Load() {
			reason = "disarmed"
		} else if time.Now().Before(pendingUntil) || recordingHoldActive() {
			reason = "mqtt_trigger"
		} else if mqttAppConnected.Load() {
			reason = "webrtc_session"
		} else if frameTimeout.Load() {
			reason = "frame_timeout"
		}
		log.Printf("MOTION: decoder stopped reason=%s after %d frames: read=%v, exit=%v", reason, frames, e, waitErr)
		if !motionArmed.Load() || mqttAppConnected.Load() || localComputeFlag.Load() || time.Now().Before(pendingUntil) || recordingHoldActive() {
			// Motion-triggered clip is still pulling the same RTSP stream:
			// do not kill the camera until the recorder finishes, or the
			// clip's Describe fails with connection refused.
			if !recordingActive() {
				if _, on := rtspMode(); !on {
					_ = stopDetectionCamera()
				}
			}
			continue
		}
		if !mqttAppConnected.Load() {
			writeMotionState("decoder_restarting", frames, 0, threshold)
			time.Sleep(3 * time.Second)
		}
	}
}
