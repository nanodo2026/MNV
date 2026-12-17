package main

// On-demand camera commands for the Muse device link.
//
// camera.snapshot switches the camera to the 640x480 video profile, grabs
// one frame from the local RTSP stream, rotates it upright (the sensor is
// mounted upside down), JPEG-encodes it in Go and returns it inline.
// camera.record starts a normal local clip through startClipRecording;
// the finished clip is announced through MuseNotifyClipReady like a
// motion clip, with reason "manual".

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"
)

const (
	snapshotWidth  = 640
	snapshotHeight = 480
)

func waitRTSPReady() bool {
	for i := 0; i < 20; i++ {
		c, e := net.DialTimeout("tcp", "127.0.0.1:554", 300*time.Millisecond)
		if e == nil {
			c.Close()
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func museCameraSnapshot(params map[string]any) map[string]any {
	if recordingActive() {
		return museErr("recording in progress")
	}
	quality := int(museParamInt(params, "quality", 85))
	if quality < 30 {
		quality = 30
	}
	if quality > 95 {
		quality = 95
	}
	if url, on := rtspMode(); on {
		return museRTSPCameraSnapshot(url, quality)
	}
	holdCamera(10)
	defer cameraHoldUntil.Store(0)
	if err := switchMotionCameraRecord(videoCapture); err != nil {
		return museErr("camera: " + err.Error())
	}
	defer func() {
		if !mqttAppConnected.Load() {
			_ = switchMotionCamera(detectionCapture)
		}
	}()
	jpg, err := grabLocalJPEG(quality)
	if err != nil {
		return museErr("camera: " + err.Error())
	}
	sum := md5.Sum(jpg)
	return museOK(map[string]any{
		"format":   "jpeg",
		"width":    snapshotWidth,
		"height":   snapshotHeight,
		"size":     len(jpg),
		"md5":      hex.EncodeToString(sum[:]),
		"data_b64": base64.StdEncoding.EncodeToString(jpg),
	})
}

// grabLocalJPEG grabs one upright 640x480 JPEG from the local
// RTSP stream. The caller must already have switched the camera
// to the video profile. Shared by camera.snapshot and gauge.read.
func grabLocalJPEG(quality int) ([]byte, error) {
	if !waitRTSPReady() {
		return nil, fmt.Errorf("rtsp not ready")
	}
	// Let exposure settle, then grab 8 frames and keep the last one so
	// the picture is stable. Frames land in a scratch file; only the
	// final frame is read into memory.
	time.Sleep(500 * time.Millisecond)
	scratch := clipDir + "/.snapshot.raw"
	defer os.Remove(scratch)
	// yuv420p output avoids ffmpeg's colorspace conversion buffers, and
	// one decoder thread keeps frame memory small on this 54 MB board.
	cmd := exec.Command("ffmpeg", "-y", "-threads", "1", "-rtsp_transport", "tcp",
		"-i", clipSourceURL,
		"-frames:v", "8",
		"-f", "rawvideo", "-pix_fmt", "yuv420p", scratch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("frame grab failed: %s %s", err.Error(), string(out))
	}
	frameBytes := snapshotWidth * snapshotHeight * 3 / 2 // yuv420p
	f, err := os.Open(scratch)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() < int64(frameBytes) {
		return nil, fmt.Errorf("short frame %d bytes", info.Size())
	}
	if _, err := f.Seek(info.Size()-int64(frameBytes), 0); err != nil {
		return nil, err
	}
	raw := make([]byte, frameBytes)
	if _, err := io.ReadFull(f, raw); err != nil {
		return nil, err
	}
	jpg, err := yuv420pToJPEG(raw, snapshotWidth, snapshotHeight, true, quality)
	if err != nil {
		return nil, fmt.Errorf("jpeg encode failed: %s", err.Error())
	}
	return jpg, nil
}

func museCameraRecord(params map[string]any) map[string]any {
	if localComputeBlocked("camera.record") {
		return museErr("task_busy: local compute in progress — recording blocked until it clears")
	}
	seconds := int(museParamInt(params, "seconds", 10))
	name, err := startClipRecording(seconds, "manual")
	if err != nil {
		return museErr(err.Error())
	}
	return museOK(map[string]any{
		"started": true,
		"name":    name,
		"path":    clipDir + "/" + name,
		"seconds": seconds,
	})
}

// yuv420pToJPEG converts one yuv420p frame to a JPEG. rotate=true
// turns the frame 180 degrees (the MIPI sensor is mounted upside
// down); external RTSP cameras are already upright.
func yuv420pToJPEG(raw []byte, w, h int, rotate bool, quality int) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	yPlane := raw[:w*h]
	uPlane := raw[w*h : w*h*5/4]
	vPlane := raw[w*h*5/4:]
	clamp := func(v int) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			sx, sy := x, y
			if rotate {
				sx = w - 1 - x
				sy = h - 1 - y
			}
			yy := int(yPlane[sy*w+sx])
			ci := (sy/2)*(w/2) + sx/2
			uu := int(uPlane[ci]) - 128
			vv := int(vPlane[ci]) - 128
			di := img.PixOffset(x, y)
			img.Pix[di+0] = clamp(yy + (359*vv)>>8)
			img.Pix[di+1] = clamp(yy - (88*uu)>>8 - (183*vv)>>8)
			img.Pix[di+2] = clamp(yy + (454*uu)>>8)
			img.Pix[di+3] = 0xff
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var rtspDimsRe = regexp.MustCompile(`(\d+)x(\d+), [0-9]+ (?:fps|tbr)`)

// museRTSPCameraSnapshot grabs one frame from the RTSP camera at its
// native size and returns it as a JPEG, upright.
func museRTSPCameraSnapshot(url string, quality int) map[string]any {
	if !waitRTSPHost(url) {
		return museErr("camera: rtsp not ready")
	}
	scratch := clipDir + "/.snapshot-rtsp.raw"
	defer os.Remove(scratch)
	cmd := exec.Command("ffmpeg", "-y", "-threads", "1", "-rtsp_transport", "tcp",
		"-i", url,
		"-an", "-frames:v", "8",
		"-f", "rawvideo", "-pix_fmt", "yuv420p", scratch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return museErr("camera: frame grab failed: " + err.Error())
	}
	m := rtspDimsRe.FindSubmatch(out)
	if m == nil {
		return museErr("camera: stream size not found")
	}
	w, _ := strconv.Atoi(string(m[1]))
	h, _ := strconv.Atoi(string(m[2]))
	if w < 16 || h < 16 || w > 1920 || h > 1080 || w%2 != 0 || h%2 != 0 {
		return museErr("camera: bad stream size")
	}
	frameBytes := w * h * 3 / 2
	f, err := os.Open(scratch)
	if err != nil {
		return museErr("camera: " + err.Error())
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return museErr("camera: " + err.Error())
	}
	if info.Size() < int64(frameBytes) {
		return museErr(fmt.Sprintf("camera: short frame %d bytes", info.Size()))
	}
	if _, err := f.Seek(info.Size()-int64(frameBytes), 0); err != nil {
		return museErr("camera: " + err.Error())
	}
	raw := make([]byte, frameBytes)
	if _, err := io.ReadFull(f, raw); err != nil {
		return museErr("camera: " + err.Error())
	}
	jpg, err := yuv420pToJPEG(raw, w, h, false, quality)
	if err != nil {
		return museErr("camera: jpeg encode failed: " + err.Error())
	}
	sum := md5.Sum(jpg)
	return museOK(map[string]any{
		"format":   "jpeg",
		"width":    w,
		"height":   h,
		"size":     len(jpg),
		"md5":      hex.EncodeToString(sum[:]),
		"data_b64": base64.StdEncoding.EncodeToString(jpg),
	})
}
