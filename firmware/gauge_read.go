package main

// Gauge reading as a single local-compute task (frank, 2026-12-14).
//
// gauge.read runs strictly alone under the local-compute flag
// (task_arbiter.go): the flag is set before capture, WebRTC video
// starts are rejected while it is set, and it clears only after the
// result JSON and frame JPEG are saved and fsynced. Motion detection
// (the other camera consumer) is paused for the read and restored
// after. A WebRTC session or an active recording makes gauge.read
// reject immediately — tasks never overlap on this 54 MB board.
//
// The needle algorithm is the pure-stdlib radial brightness scan
// from the gauge prototype: per frame, mean brightness along rays
// from the calibrated dial centre, needle = brightest smoothed
// angular run (centroid-refined), linear angle->value map from a
// two-point calibration. Calibration arrives per call and is
// persisted to /mnt/UDISK/nanodo-gauge.json; gauge.calibrate sets it
// without a read.

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// gaugeMinMemAvailableKB is the memory floor for starting a gauge
// read, checked against MemAvailable (not MemFree). A read needs
// the ffmpeg grab plus raw/RGBA/JPEG frame buffers (~3 MB of frame
// memory) on top of the running firmware; below 8 MB available the
// board is already in the pressure zone that wedged it on
// 2026-12-14, so the read aborts before capture instead. MemFree
// is the wrong signal on this 54 MB board: page cache keeps it at
// ~5-8 MB even when ~18 MB is actually available, so a MemFree
// floor aborted healthy reads (seen live 2026-12-14). MemAvailable
// is the kernel estimate of memory usable for new allocations
// without swapping — the real pressure signal.
const gaugeMinMemAvailableKB = 8192

var gaugeCalPath = "/mnt/UDISK/nanodo-gauge.json"
var gaugeDir = "/mnt/UDISK/nanodo-gauge"
var gaugeMeminfoPath = "/proc/meminfo"

// Injectable seams for the WSL harness; production defaults below.
var gaugeWebRTCActiveFn = func() bool {
	return videoTransportActive.Load() || mqttAppConnected.Load()
}
var gaugeRecordingActiveFn = recordingActive
var gaugeMotionArmedFn = func() bool { return motionArmed.Load() }
var gaugeMemAvailableKBFn = gaugeMemAvailableKB
var gaugeCaptureFn = gaugeCaptureJPEG
var gaugePauseMotionFn = gaugePauseMotion
var gaugeRestoreMotionFn = gaugeRestoreMotion
var gaugeAlarmFn = gaugePlayAlarm

type gaugeCal struct {
	CX   float64 `json:"cx"`
	CY   float64 `json:"cy"`
	R0   float64 `json:"r0"`
	R1   float64 `json:"r1"`
	AMin float64 `json:"a_min"`
	AMax float64 `json:"a_max"`
	VMin float64 `json:"v_min"`
	VMax float64 `json:"v_max"`
}

func gaugeParamFloat(params map[string]any, key string) (float64, bool) {
	v, ok := params[key].(float64)
	return v, ok
}

// gaugeCalFromParams reads a full calibration from call params.
// present=false means no calibration keys were given at all.
func gaugeCalFromParams(params map[string]any) (cal gaugeCal, present bool, err error) {
	keys := []string{"cx", "cy", "r0", "r1", "a_min", "a_max", "v_min", "v_max"}
	vals := map[string]float64{}
	for _, k := range keys {
		if v, ok := gaugeParamFloat(params, k); ok {
			vals[k] = v
			present = true
		}
	}
	if !present {
		return cal, false, nil
	}
	for _, k := range keys {
		if _, ok := vals[k]; !ok {
			return cal, true, fmt.Errorf("gauge: calibration incomplete, missing %s (need cx,cy,r0,r1,a_min,a_max,v_min,v_max)", k)
		}
	}
	cal = gaugeCal{
		CX: vals["cx"], CY: vals["cy"], R0: vals["r0"], R1: vals["r1"],
		AMin: vals["a_min"], AMax: vals["a_max"], VMin: vals["v_min"], VMax: vals["v_max"],
	}
	if err := gaugeValidateCal(cal); err != nil {
		return cal, true, err
	}
	return cal, true, nil
}

func gaugeValidateCal(cal gaugeCal) error {
	if cal.R0 <= 0 || cal.R1 <= cal.R0 {
		return fmt.Errorf("gauge: bad radius band r0=%v r1=%v", cal.R0, cal.R1)
	}
	sweep := math.Mod(cal.AMin-cal.AMax, 360.0)
	if sweep < 0 {
		sweep += 360
	}
	if sweep < 10 || sweep > 350 {
		return fmt.Errorf("gauge: bad angle sweep a_min=%v a_max=%v", cal.AMin, cal.AMax)
	}
	if cal.VMax == cal.VMin {
		return fmt.Errorf("gauge: v_min and v_max must differ")
	}
	return nil
}

func gaugeLoadCal() (gaugeCal, error) {
	var cal gaugeCal
	raw, err := os.ReadFile(gaugeCalPath)
	if err != nil {
		return cal, err
	}
	if err := json.Unmarshal(raw, &cal); err != nil {
		return cal, err
	}
	if err := gaugeValidateCal(cal); err != nil {
		return cal, err
	}
	return cal, nil
}

func gaugeSaveCal(cal gaugeCal) error {
	raw, err := json.Marshal(cal)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(gaugeCalPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(gaugeCalPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func gaugeCalPayload(cal gaugeCal) map[string]any {
	return map[string]any{
		"cx": cal.CX, "cy": cal.CY, "r0": cal.R0, "r1": cal.R1,
		"a_min": cal.AMin, "a_max": cal.AMax, "v_min": cal.VMin, "v_max": cal.VMax,
	}
}

func museGaugeCalibrate(params map[string]any) map[string]any {
	cal, present, err := gaugeCalFromParams(params)
	if err != nil {
		return museErr(err.Error())
	}
	if !present {
		return museErr("gauge: gauge.calibrate needs cx,cy,r0,r1,a_min,a_max,v_min,v_max")
	}
	if err := gaugeSaveCal(cal); err != nil {
		return museErr("gauge: save calibration failed: " + err.Error())
	}
	log.Printf("GAUGE: calibration saved to %s", gaugeCalPath)
	return museOK(map[string]any{"saved": gaugeCalPath, "calibration": gaugeCalPayload(cal)})
}

func gaugeMemAvailableKB() int64 {
	raw, err := os.ReadFile(gaugeMeminfoPath)
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				v, err := strconv.ParseInt(fields[1], 10, 64)
				if err == nil {
					return v
				}
			}
		}
	}
	return -1
}

// gaugePauseMotion stops the motion decoder and holds the camera so
// the motion loop cannot switch profiles mid-read.
func gaugePauseMotion() error {
	holdCamera(30)
	if err := stopMotionDecoder(); err != nil {
		return err
	}
	log.Println("GAUGE: motion detection paused for gauge read")
	return nil
}

// gaugeRestoreMotion returns the camera to the idle detection
// profile and clears the hold; the motion loop re-registers its
// decoder on its next pass if still armed.
func gaugeRestoreMotion() {
	if !mqttAppConnected.Load() {
		if err := switchMotionCamera(detectionCapture); err != nil {
			log.Printf("GAUGE: restore detection profile failed: %v", err)
		}
	}
	cameraHoldUntil.Store(0)
	log.Println("GAUGE: motion detection restored")
}

// gaugeCaptureJPEG grabs one upright frame through the same paths
// camera.snapshot uses: RTSP camera when RTSP mode is on, else the
// MIPI camera switched to the video profile.
func gaugeCaptureJPEG(quality int) (jpg []byte, w, h int, source string, err error) {
	if url, on := rtspMode(); on {
		res := museRTSPCameraSnapshot(url, quality)
		if ok, _ := res["ok"].(bool); !ok {
			msg, _ := res["error"].(string)
			return nil, 0, 0, "rtsp", fmt.Errorf("%s", msg)
		}
		payload, _ := res["payload"].(map[string]any)
		b64, _ := payload["data_b64"].(string)
		jpg, err = base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, 0, 0, "rtsp", err
		}
		w = int(museParamInt(payload, "width", 0))
		h = int(museParamInt(payload, "height", 0))
		return jpg, w, h, "rtsp", nil
	}
	if err := switchMotionCameraRecord(videoCapture); err != nil {
		return nil, 0, 0, "mipi", err
	}
	jpg, err = grabLocalJPEG(quality)
	if err != nil {
		return nil, 0, 0, "mipi", err
	}
	return jpg, snapshotWidth, snapshotHeight, "mipi", nil
}

func gaugeGrayAt(img image.Image, x, y int) float64 {
	r, g, b, _ := img.At(x, y).RGBA()
	return (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)) / 257.0
}

// gaugeNeedleAngle returns the needle direction in degrees
// (0=east, CCW) and the smoothed peak contrast score.
func gaugeNeedleAngle(img image.Image, cal gaugeCal) (float64, float64) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	const step = 0.25
	n := int(360.0 / step)
	scores := make([]float64, n)
	for i := 0; i < n; i++ {
		rad := float64(i) * step * math.Pi / 180.0
		dx, dy := math.Cos(rad), -math.Sin(rad)
		sum, cnt := 0.0, 0
		for r := cal.R0; r < cal.R1; r += 1.0 {
			x := int(cal.CX + dx*r)
			y := int(cal.CY + dy*r)
			if x < 0 || x >= w || y < 0 || y >= h {
				continue
			}
			sum += gaugeGrayAt(img, x, y)
			cnt++
		}
		if cnt > 0 {
			scores[i] = sum / float64(cnt)
		}
	}
	// Contrast scoring: a needle is a bright line on a darker dial, so
	// score each ray against its flanks (+/-6 deg). Broad bright areas
	// (dial-face lighting gradient, coloured arcs, sub-dial numerals)
	// score near zero; only a thin bright radial line scores high. On
	// frank's blurry live gauge photo the plain brightness scan locked
	// onto the bright lower dial face (306 deg); contrast scoring
	// finds the needle (83.7 deg -> 21.2 C).
	f := int(6.0 / step)
	contrast := make([]float64, n)
	for i := 0; i < n; i++ {
		contrast[i] = scores[i] - 0.5*(scores[(i+f)%n]+scores[(i-f+n)%n])
	}
	k := int(5.0 / step)
	smooth := make([]float64, n)
	for i := 0; i < n; i++ {
		s := 0.0
		for j := -k / 2; j <= k/2; j++ {
			s += contrast[(i+j+n)%n]
		}
		smooth[i] = s / float64(k+1)
	}
	// Restrict the peak search to the calibrated sweep (plus a small
	// margin for a needle resting past an end stop): the needle
	// physically cannot point outside it, and the exclusion rejects
	// the needle tail and sub-dial clutter below the dial.
	const margin = 5.0
	sweep := math.Mod(cal.AMin-cal.AMax, 360.0)
	if sweep < 0 {
		sweep += 360
	}
	allowed := func(a float64) bool {
		pos := math.Mod(cal.AMin+margin-a, 360.0)
		if pos < 0 {
			pos += 360
		}
		return pos <= sweep+2*margin
	}
	bi := -1
	for i := 0; i < n; i++ {
		if !allowed(float64(i) * step) {
			continue
		}
		if bi < 0 || smooth[i] > smooth[bi] {
			bi = i
		}
	}
	if bi < 0 { // degenerate sweep: fall back to the global peak
		bi = 0
		for i := 1; i < n; i++ {
			if smooth[i] > smooth[bi] {
				bi = i
			}
		}
	}
	lo, hi := bi-k, bi+k
	mn := math.Inf(1)
	for j := lo; j <= hi; j++ {
		if v := smooth[(j+n)%n]; v < mn {
			mn = v
		}
	}
	num, den := 0.0, 0.0
	for j := lo; j <= hi; j++ {
		wgt := smooth[(j+n)%n] - mn
		num += float64(j) * step * wgt
		den += wgt
	}
	ang := float64(bi) * step
	if den > 0 {
		ang = math.Mod(num/den, 360.0)
		if ang < 0 {
			ang += 360
		}
	}
	return ang, smooth[bi]
}

func gaugeValueFromAngle(ang float64, cal gaugeCal) float64 {
	sweep := math.Mod(cal.AMin-cal.AMax, 360.0)
	if sweep < 0 {
		sweep += 360
	}
	rel := math.Mod(cal.AMin-ang, 360.0)
	if rel < 0 {
		rel += 360
	}
	return cal.VMin + rel/sweep*(cal.VMax-cal.VMin)
}

// gaugeWriteFileSync writes data and fsyncs before returning, so a
// saved result survives a power cut.
func gaugeWriteFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func gaugeSyncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// gaugePlayAlarm sounds a short local beep through the existing
// speaker path when a reading crosses its threshold.
func gaugePlayAlarm() bool {
	if !customerPlaying.CompareAndSwap(false, true) {
		log.Println("GAUGE: alarm skipped, speaker busy")
		return false
	}
	wav := gaugeBeepWAV()
	go func() {
		defer customerPlaying.Store(false)
		if err := playCustomerWAV(wav); err != nil {
			log.Printf("GAUGE: alarm playback failed: %v", err)
			return
		}
		log.Println("GAUGE: alarm beep played")
	}()
	return true
}

// gaugeBeepWAV builds a 0.4 s 880 Hz beep, PCM 16-bit mono 16 kHz
// with a plain 44-byte header (the board speaker format).
func gaugeBeepWAV() []byte {
	const rate = 16000
	const seconds = 0.4
	n := int(rate * seconds)
	data := make([]byte, 44+n*2)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(36+n*2))
	copy(data[8:12], "WAVE")
	copy(data[12:16], "fmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(data[22:24], 1) // mono
	binary.LittleEndian.PutUint32(data[24:28], rate)
	binary.LittleEndian.PutUint32(data[28:32], rate*2)
	binary.LittleEndian.PutUint16(data[32:34], 2)
	binary.LittleEndian.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], uint32(n*2))
	for i := 0; i < n; i++ {
		v := int16(9000 * math.Sin(2*math.Pi*880*float64(i)/rate))
		binary.LittleEndian.PutUint16(data[44+i*2:], uint16(v))
	}
	return data
}

func museGaugeRead(params map[string]any) map[string]any {
	// ON DUTY gate: the gauge job only runs while the board is on
	// duty. Off duty the read is refused duty_off so the scheduler
	// skips silently instead of failing.
	if !dutyOn() {
		log.Println("GAUGE: read rejected duty_off — board is off duty")
		return museErr("duty_off: board is off duty — turn duty on (duty.set) to run the gauge job")
	}

	// Calibration: per-call wins and is persisted; else last saved.
	cal, present, err := gaugeCalFromParams(params)
	if err != nil {
		return museErr(err.Error())
	}
	if present {
		if err := gaugeSaveCal(cal); err != nil {
			return museErr("gauge: save calibration failed: " + err.Error())
		}
	} else {
		cal, err = gaugeLoadCal()
		if err != nil {
			return museErr("gauge: no calibration — pass cx,cy,r0,r1,a_min,a_max,v_min,v_max or call gauge.calibrate first")
		}
	}

	// Single-task rule: reject outright if WebRTC or a recording
	// already owns the board. No queueing, no preemption.
	if gaugeWebRTCActiveFn() {
		log.Println("GAUGE: read rejected task_busy — WebRTC session active")
		return museErr("task_busy: WebRTC session active — gauge read needs the board to itself; disconnect WebRTC first")
	}
	if gaugeRecordingActiveFn() {
		log.Println("GAUGE: read rejected task_busy — recording in progress")
		return museErr("task_busy: recording in progress")
	}

	release, err := localComputeAcquire("gauge")
	if err != nil {
		return museErr(err.Error())
	}
	// Backstop only: the normal path releases explicitly after the
	// result is saved. Release is idempotent.
	defer release()

	wasArmed := gaugeMotionArmedFn()
	// Restore always returns the camera to the detection profile
	// and clears the hold, armed or not.
	restoreMotion := func() { gaugeRestoreMotionFn() }
	if wasArmed {
		if err := gaugePauseMotionFn(); err != nil {
			release()
			return museErr("gauge: pause motion detection failed: " + err.Error())
		}
	}

	memAvailable := gaugeMemAvailableKBFn()
	if memAvailable >= 0 && memAvailable < gaugeMinMemAvailableKB {
		log.Printf("GAUGE: abort before capture — MemAvailable %d kB below %d kB floor", memAvailable, gaugeMinMemAvailableKB)
		restoreMotion()
		release()
		return museErr(fmt.Sprintf("gauge: low memory: MemAvailable %d kB below %d kB floor — aborted before capture, flag released", memAvailable, gaugeMinMemAvailableKB))
	}

	quality := int(museParamInt(params, "quality", 85))
	if quality < 30 {
		quality = 30
	}
	if quality > 95 {
		quality = 95
	}
	jpg, w, h, source, err := gaugeCaptureFn(quality)
	if err != nil {
		restoreMotion()
		release()
		return museErr("gauge: capture failed: " + err.Error())
	}
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		restoreMotion()
		release()
		return museErr("gauge: decode frame failed: " + err.Error())
	}
	angle, peak := gaugeNeedleAngle(img, cal)
	value := gaugeValueFromAngle(angle, cal)

	thrHigh, hasHigh := gaugeParamFloat(params, "threshold")
	thrLow, hasLow := gaugeParamFloat(params, "threshold_low")
	over := (hasHigh && value > thrHigh) || (hasLow && value < thrLow)

	now := time.Now()
	stamp := now.Format("20060102-150405")
	frameName := "gauge-" + stamp + ".jpg"
	resultName := "gauge-" + stamp + ".json"
	result := map[string]any{
		"timestamp":       now.Format(time.RFC3339),
		"unix":            now.Unix(),
		"value":           math.Round(value*10) / 10,
		"angle_deg":       math.Round(angle*10) / 10,
		"peak":            math.Round(peak*10) / 10,
		"source":          source,
		"width":           w,
		"height":          h,
		"frame":           frameName,
		"calibration":     gaugeCalPayload(cal),
		"memavailable_kb": memAvailable,
		"motion_paused":   wasArmed,
		"over_threshold":  over,
		"task_flag_owner": "gauge",
	}
	if hasHigh {
		result["threshold"] = thrHigh
	}
	if hasLow {
		result["threshold_low"] = thrLow
	}
	resultJSON, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		restoreMotion()
		release()
		return museErr("gauge: encode result failed: " + err.Error())
	}

	// Save BEFORE releasing the flag: frame first, then result,
	// both fsynced, then the directory.
	if err := os.MkdirAll(gaugeDir, 0o755); err != nil {
		restoreMotion()
		release()
		return museErr("gauge: create result dir failed: " + err.Error())
	}
	framePath := filepath.Join(gaugeDir, frameName)
	resultPath := filepath.Join(gaugeDir, resultName)
	if err := gaugeWriteFileSync(framePath, jpg); err != nil {
		restoreMotion()
		release()
		return museErr("gauge: save frame failed: " + err.Error())
	}
	if err := gaugeWriteFileSync(resultPath, resultJSON); err != nil {
		restoreMotion()
		release()
		return museErr("gauge: save result failed: " + err.Error())
	}
	gaugeSyncDir(gaugeDir)
	log.Printf("GAUGE: saved %s value=%.1f angle=%.1f peak=%.0f over=%v", resultPath, value, angle, peak, over)

	alarmPlayed := false
	if over {
		alarmPlayed = gaugeAlarmFn()
	}

	restoreMotion()
	release()
	log.Println("GAUGE: done — result saved, flag released, WebRTC allowed again")

	payload := map[string]any{
		"value":           math.Round(value*10) / 10,
		"angle_deg":       math.Round(angle*10) / 10,
		"peak":            math.Round(peak*10) / 10,
		"source":          source,
		"frame":           framePath,
		"result_file":     resultPath,
		"over_threshold":  over,
		"alarm_played":    alarmPlayed,
		"memavailable_kb": memAvailable,
		"calibration":     gaugeCalPayload(cal),
	}
	if hasHigh {
		payload["threshold"] = thrHigh
	}
	if hasLow {
		payload["threshold_low"] = thrLow
	}
	return museOK(payload)
}
