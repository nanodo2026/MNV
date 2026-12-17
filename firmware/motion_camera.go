package main

import (
	"context"
	"errors"
	"log"
	"nd-v26bx/boundedlog"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/pion/webrtc/v3"
)

type captureProfile struct {
	name               string
	width, height, fps int
}

var detectionCapture = captureProfile{"detection", 240, 160, 2}
var videoCapture = captureProfile{"video", 640, 480, 20}

type motionCameraProcess struct {
	command   *exec.Cmd
	done      chan struct{}
	profile   captureProfile
	driverFPS float64
}

// Access to the managed camera and the existing mipiRunning flag uses mipiMu.
var managedMotionCamera *motionCameraProcess

type motionDecoderTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

var motionDecoderMu sync.Mutex
var activeMotionDecoder *motionDecoderTask

func registerMotionDecoder(cancel context.CancelFunc) *motionDecoderTask {
	motionDecoderMu.Lock()
	defer motionDecoderMu.Unlock()
	if mqttAppConnected.Load() || !motionArmed.Load() || localComputeFlag.Load() {
		return nil
	}
	task := &motionDecoderTask{cancel: cancel, done: make(chan struct{})}
	activeMotionDecoder = task
	return task
}

func (task *motionDecoderTask) finish() {
	motionDecoderMu.Lock()
	defer motionDecoderMu.Unlock()
	if activeMotionDecoder == task {
		activeMotionDecoder = nil
	}
	close(task.done)
}

func stopMotionDecoder() error {
	motionDecoderMu.Lock()
	task := activeMotionDecoder
	motionDecoderMu.Unlock()
	if task == nil {
		return nil
	}
	task.cancel()
	select {
	case <-task.done:
		return nil
	case <-time.After(8 * time.Second):
		return errors.New("motion decoder did not stop")
	}
}

// The caller holds mipiMu until the previous process has actually exited.
func stopMotionCameraLocked() error {
	camera := managedMotionCamera
	if camera == nil {
		return nil
	}
	_ = camera.command.Process.Signal(syscall.SIGTERM)
	select {
	case <-camera.done:
	case <-time.After(2 * time.Second):
		_ = camera.command.Process.Kill()
		select {
		case <-camera.done:
		case <-time.After(3 * time.Second):
			return errors.New("camera did not stop")
		}
	}
	managedMotionCamera = nil
	mipiRunning = false
	// Let the driver release the capture buffers before reopening the camera.
	time.Sleep(200 * time.Millisecond)
	return nil
}

func stopDetectionCamera() error {
	mipiMu.Lock()
	defer mipiMu.Unlock()
	if managedMotionCamera == nil || managedMotionCamera.profile != detectionCapture {
		return nil
	}
	return stopMotionCameraLocked()
}

func switchMotionCamera(profile captureProfile) error {
	return switchMotionCameraInternal(profile, true)
}

// switchMotionCameraRecord switches the camera for a local clip, without
// the WebRTC-session guard: recording is 640x480 even with no session.
func switchMotionCameraRecord(profile captureProfile) error {
	return switchMotionCameraInternal(profile, false)
}

func switchMotionCameraInternal(profile captureProfile, requireSession bool) error {
	mipiMu.Lock()
	defer mipiMu.Unlock()
	if requireSession && ((profile == detectionCapture && mqttAppConnected.Load()) ||
		(profile == videoCapture && !mqttAppConnected.Load())) {
		return errors.New("camera session changed")
	}
	if managedMotionCamera != nil && managedMotionCamera.profile == profile {
		select {
		case <-managedMotionCamera.done:
		default:
			return nil
		}
	}
	if err := stopMotionCameraLocked(); err != nil {
		return err
	}
	if existingMIPI() {
		return errors.New("camera is owned by another process")
	}
	driverFPS, rateErr := configureCaptureFrameRate(profile.fps)
	if rateErr != nil {
		log.Printf("MOTION: capture rate query failed: %v", rateErr)
	} else if driverFPS != float64(profile.fps) {
		log.Printf("MOTION: requested capture %dfps; driver accepted %.2ffps; analysis remains wall-clock limited",
			profile.fps, driverFPS)
	}
	command := exec.Command("/usr/bin/tinyvisionIpcV1", strconv.Itoa(profile.width),
		strconv.Itoa(profile.height), strconv.Itoa(profile.fps))
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	output := boundedlog.New("motion-camera.log")
	command.Stdout = output
	command.Stderr = output
	if err := command.Start(); err != nil {
		return err
	}
	camera := &motionCameraProcess{command: command, done: make(chan struct{}), profile: profile, driverFPS: driverFPS}
	managedMotionCamera = camera
	mipiRunning = true
	log.Printf("MOTION: capture mode=%s %dx%d %dfps pid=%d",
		profile.name, profile.width, profile.height, profile.fps, command.Process.Pid)
	go func() {
		err := command.Wait()
		close(camera.done)
		mipiMu.Lock()
		if managedMotionCamera == camera {
			managedMotionCamera = nil
			mipiRunning = false
		}
		mipiMu.Unlock()
		log.Printf("MOTION: capture mode=%s stopped: %v", profile.name, err)
	}()
	return nil
}

func motionCaptureProfile() (captureProfile, float64) {
	mipiMu.Lock()
	defer mipiMu.Unlock()
	if managedMotionCamera != nil {
		return managedMotionCamera.profile, managedMotionCamera.driverFPS
	}
	return captureProfile{"off", 0, 0, 0}, 0
}

func startMotionVideo(dc *webrtc.DataChannel) {
	if localComputeBlocked("startMotionVideo") {
		videoTransportActive.Store(false)
		sendJSONToPC(dc, map[string]interface{}{
			"cmd": "mipi_video_status", "status": "failed", "reason": "task_busy",
		})
		return
	}
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen || !mqttAppConnected.Load() {
		// start_mipi already claimed the transport above; if video never
		// starts, release it here or motion detection stays paused_for_video
		// forever with no stream to clear it.
		videoTransportActive.Store(false)
		return
	}
	sendJSONToPC(dc, map[string]interface{}{
		"cmd": "mipi_video_status", "status": "starting", "url": "rtsp://127.0.0.1/live",
	})
	err := stopMotionDecoder()
	if err == nil {
		err = switchMotionCamera(videoCapture)
	}
	if err != nil {
		log.Printf("MOTION: video switch failed: %v", err)
		sendJSONToPC(dc, map[string]interface{}{
			"cmd": "mipi_video_status", "status": "failed", "reason": err.Error(),
		})
		// Camera switch failed: video never starts, so release the transport
		// claim or motion detection stays paused_for_video forever.
		videoTransportActive.Store(false)
		return
	}
	go connectMIPIRTSPWhenReady(dc)
}
