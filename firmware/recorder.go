package main

// Local clip recorder.
//
// This is the only writer of recorded video on the board. It pulls the same
// rtsp://127.0.0.1/live stream that the WebRTC video path and the motion
// decoder read, copies the H.264 bitstream without re-encoding, and packages
// it into an MP4 that the WebApp can download through the existing data
// channel. Nothing here touches WebRTC, MQTT or GPIO.

import (
	"errors"
	"fmt"
	ndurl "github.com/aler9/gortsplib/v2/pkg/url"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aler9/gortsplib/v2"
	"github.com/aler9/gortsplib/v2/pkg/format"
	"github.com/pion/rtp"
)

const (
	clipDir       = "/mnt/UDISK/nanodo-downloads"
	clipSourceURL = "rtsp://127.0.0.1/live"
	clipMaxFiles  = 200
	clipMaxBytes  = 2 << 30 // 2 GiB
	clipMaxSecond = 300
)

// cameraHoldUntil keeps the motion loop from switching the camera back
// to the detection profile while a clip (motion or manual) or a
// snapshot is using the video profile. The motion loop treats an
// active hold like its own pendingUntil window.
var cameraHoldUntil atomic.Int64

func recordingHoldActive() bool {
	return time.Now().UnixNano() < cameraHoldUntil.Load()
}

func holdCamera(seconds int) {
	cameraHoldUntil.Store(time.Now().Add(time.Duration(seconds+20) * time.Second).UnixNano())
}

var (
	recMu       sync.Mutex
	recActive   bool
	recStarted  time.Time
	recLastFile string
	recLastErr  string
	recLastWhy  string
	recTotal    int64
)

// startClipRecording begins one clip of the given length. It returns the file
// name immediately; the clip is written on its own goroutine. Only one clip
// runs at a time, whichever source asks for it.
func startClipRecording(seconds int, reason string) (string, error) {
	if seconds < 1 || seconds > clipMaxSecond {
		return "", fmt.Errorf("seconds must be 1..%d", clipMaxSecond)
	}
	if reason == "" {
		reason = "manual"
	}
	recMu.Lock()
	if recActive {
		recMu.Unlock()
		return "", errors.New("recording in progress")
	}
	recActive = true
	recStarted = time.Now()
	recLastErr = ""
	recLastWhy = reason
	recMu.Unlock()

	// Recording source: the RTSP camera when RTSP mode is on (the
	// record_url main stream when dual-stream is configured, with
	// the detection stream as fallback), else the MIPI camera
	// switched to its 640x480 video profile.
	rtspReady := false
	srcURL := clipSourceURL
	fallbackURL := ""
	if recURL, rtspOn := rtspRecordMode(); rtspOn {
		srcURL = recURL
		if detURL, _ := rtspMode(); detURL != recURL {
			fallbackURL = detURL
		}
		rtspReady = waitRTSPHost(recURL)
	} else {
		if err := switchMotionCameraRecord(videoCapture); err != nil {
			recMu.Lock()
			recActive = false
			recLastErr = "camera: " + err.Error()
			recMu.Unlock()
			return "", err
		}
		for i := 0; i < 20; i++ {
			c, e := net.DialTimeout("tcp", "127.0.0.1:554", 300*time.Millisecond)
			if e == nil {
				c.Close()
				rtspReady = true
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !rtspReady {
		recMu.Lock()
		recActive = false
		recLastErr = "camera: rtsp not ready"
		recMu.Unlock()
		return "", errors.New("rtsp not ready")
	}

	name := fmt.Sprintf("clip-%s-%s.mp4", time.Now().Format("20060102-150405"), sanitizeReason(reason))
	path := filepath.Join(clipDir, name)
	recMu.Lock()
	recLastFile = name
	recMu.Unlock()
	holdCamera(seconds)

	go recordClip(path, seconds, reason, srcURL, fallbackURL)
	return name, nil
}

func sanitizeReason(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 24 {
		out = out[:24]
	}
	if out == "" {
		out = "clip"
	}
	return out
}

func setRecError(msg string) {
	recMu.Lock()
	recLastErr = msg
	recMu.Unlock()
	log.Printf("REC: %s", msg)
}

func recordClip(path string, seconds int, reason string, srcURL string, fallbackURL string) {
	defer func() {
		recMu.Lock()
		recActive = false
		recMu.Unlock()
		cameraHoldUntil.Store(0)
	}()
	// Leave the camera in the detection profile so motion detection can
	// resume; a live WebRTC session keeps the video profile.
	defer func() {
		if _, on := rtspMode(); !on && !mqttAppConnected.Load() {
			_ = switchMotionCamera(detectionCapture)
		}
	}()

	if recordClipOnce(path, seconds, reason, srcURL) {
		return
	}
	// Dual-stream safety net: if recording from the main stream
	// failed, record the detection stream instead, so an alarm
	// clip is never lost to a main-stream problem.
	if fallbackURL != "" && fallbackURL != srcURL {
		log.Printf("REC: main-stream recording failed, retrying from detection stream")
		recordClipOnce(path, seconds, reason, fallbackURL)
	}
}

func recordClipOnce(path string, seconds int, reason string, srcURL string) bool {

	if err := os.MkdirAll(clipDir, 0750); err != nil {
		setRecError("download folder unavailable: " + err.Error())
		return false
	}
	f, err := os.Create(path)
	if err != nil {
		setRecError("create failed: " + err.Error())
		return false
	}

	u, err := ndurl.Parse(srcURL)
	if err != nil {
		f.Close()
		os.Remove(path)
		setRecError("bad source url")
		return false
	}
	c := &gortsplib.Client{}
	if err := c.Start(u.Scheme, u.Host); err != nil {
		f.Close()
		os.Remove(path)
		setRecError("rtsp start: " + err.Error())
		return false
	}
	defer c.Close()

	medias, baseURL, _, err := c.Describe(u)
	if err != nil {
		f.Close()
		os.Remove(path)
		setRecError("describe: " + err.Error())
		return false
	}
	var forma *format.H264
	medi := medias.FindFormat(&forma)
	if medi == nil || forma == nil || len(forma.SPS) < 4 || len(forma.PPS) < 1 {
		f.Close()
		os.Remove(path)
		setRecError("no h264 track")
		return false
	}
	if _, err := c.Setup(medi, baseURL, 0, 0); err != nil {
		f.Close()
		os.Remove(path)
		setRecError("setup: " + err.Error())
		return false
	}

	clipW, clipH := 640, 480
	if w2, h2, ok := spsDimensions(forma.SPS); ok {
		clipW, clipH = w2, h2
	}
	w, err := newMP4TrackWriter(f, clipW, clipH, forma.SPS, forma.PPS, 1000)
	if err != nil {
		f.Close()
		os.Remove(path)
		setRecError("mp4 init: " + err.Error())
		return false
	}

	depack := &h264Depacketizer{}
	var au []byte
	var auTS uint32
	var auWall time.Time
	var recStart time.Time
	var have bool
	var started bool
	var idrDelayMs atomic.Int64
	var auKey bool
	var wrote int

	flush := func(ts uint32) {
		if !have || len(au) == 0 {
			au = au[:0]
			return
		}
		if started {
			// RTP timestamps are stamped at the camera's 2 fps clock even
			// though the driver delivers 20 fps, so they would stretch a
			// 10 s clip to ~100 s. Use wall-clock arrival time instead.
			dts := uint64(auWall.Sub(recStart).Milliseconds()) * 90
			if err := w.writeSample(au, dts, auKey); err != nil {
				setRecError("write sample: " + err.Error())
			} else {
				wrote++
			}
		}
		au = au[:0]
	}

	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		if !have || pkt.Timestamp != auTS {
			if have {
				flush(auTS)
			}
			auTS = pkt.Timestamp
			auWall = time.Now()
			have = true
			auKey = false
		}
		for _, nal := range depack.push(pkt.Payload) {
			if len(nal) == 0 {
				continue
			}
			t := nal[0] & 0x1f
			if t == 7 || t == 8 || t == 9 {
				continue // SPS/PPS live in avcC, access unit delimiters are not stored
			}
			if t == 5 {
				if !started {
					idrDelayMs.Store(time.Since(recStart).Milliseconds())
					log.Printf("REC: first IDR after %d bytes, delay %dms", len(au), idrDelayMs.Load())
					started = true
				}
				auKey = true
			}
			if !started {
				continue
			}
			au = appendU32(au, uint32(len(nal)))
			au = append(au, nal...)
		}
	})

	recStart = time.Now()
	if _, err := c.Play(nil); err != nil {
		f.Close()
		os.Remove(path)
		setRecError("play: " + err.Error())
		return false
	}
	time.Sleep(time.Duration(seconds) * time.Second)
	// Frames before the first IDR are dropped, so a slow keyframe
	// (main-stream GOP can be ~2 s) would shorten the clip and
	// lose its head. Extend by the measured IDR delay, capped.
	if d := idrDelayMs.Load(); d > 0 {
		extra := time.Duration(d) * time.Millisecond
		if extra > 3*time.Second {
			extra = 3 * time.Second
		}
		time.Sleep(extra)
	}
	c.Close()
	flush(auTS)

	if wrote == 0 {
		f.Close()
		os.Remove(path)
		setRecError("no frames captured")
		return false
	}
	if err := w.close(); err != nil {
		f.Close()
		os.Remove(path)
		setRecError("mp4 close: " + err.Error())
		return false
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		setRecError("close file: " + err.Error())
		return false
	}

	recMu.Lock()
	recTotal++
	recMu.Unlock()
	pruneClips()
	log.Printf("REC: saved %s frames=%d reason=%s", filepath.Base(path), wrote, reason)
	_ = PublishMQTTEvent("clip_ready", map[string]any{
		"name":   filepath.Base(path),
		"frames": wrote,
		"reason": reason,
		"width":  clipW,
		"height": clipH,
	})
	var clipSize int64
	if info, err := os.Stat(path); err == nil {
		clipSize = info.Size()
	}
	MuseNotifyClipReady(filepath.Base(path), clipSize, reason)
	return true
}

func appendU32(b []byte, v uint32) []byte {
	return append(b, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// recorderState is included in the MQTT telemetry snapshot.
func recorderState() map[string]any {
	recMu.Lock()
	defer recMu.Unlock()
	m := map[string]any{
		"active":     recActive,
		"lastFile":   recLastFile,
		"lastReason": recLastWhy,
		"lastError":  recLastErr,
		"count":      recTotal,
	}
	if recActive {
		m["elapsedSeconds"] = int(time.Since(recStarted).Seconds())
	}
	return m
}

func recordingActive() bool {
	recMu.Lock()
	defer recMu.Unlock()
	return recActive
}

// pruneClips keeps the oldest-numbered limit and the byte budget, whichever
// is hit first. Failures are logged, never fatal.
func pruneClips() {
	entries, err := os.ReadDir(clipDir)
	if err != nil {
		return
	}
	type clip struct {
		name string
		size int64
		mod  time.Time
	}
	var clips []clip
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "clip-") || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		clips = append(clips, clip{e.Name(), info.Size(), info.ModTime()})
	}
	sort.Slice(clips, func(i, j int) bool { return clips[i].mod.After(clips[j].mod) })

	var total int64
	for i, c := range clips {
		total += c.size
		if i < clipMaxFiles && total <= clipMaxBytes {
			continue
		}
		if err := os.Remove(filepath.Join(clipDir, c.name)); err == nil {
			log.Printf("REC: pruned %s", c.name)
		}
	}
}

// deleteAllClips removes every finished clip-*.mp4 in clipDir. If a
// recording is in progress, its file is skipped. Returns the count deleted.
func deleteAllClips() int {
	recMu.Lock()
	active := recActive
	inProgress := recLastFile
	recMu.Unlock()
	entries, err := os.ReadDir(clipDir)
	if err != nil {
		log.Printf("REC: delete all clips failed: %v", err)
		return 0
	}
	deleted := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "clip-") || !strings.HasSuffix(e.Name(), ".mp4") {
			continue
		}
		if active && e.Name() == inProgress {
			continue
		}
		if err := os.Remove(filepath.Join(clipDir, e.Name())); err == nil {
			deleted++
		} else {
			log.Printf("REC: delete %s failed: %v", e.Name(), err)
		}
	}
	log.Printf("REC: deleted all clips %d", deleted)
	return deleted
}

// h264Depacketizer rebuilds NAL units from RTP payloads (RFC 6184).
type h264Depacketizer struct {
	fu     []byte
	fuType byte
}

func (d *h264Depacketizer) push(payload []byte) [][]byte {
	if len(payload) == 0 {
		return nil
	}
	t := payload[0] & 0x1f
	switch {
	case t >= 1 && t <= 23:
		return [][]byte{payload}
	case t == 24: // STAP-A
		var out [][]byte
		i := 1
		for i+2 <= len(payload) {
			l := int(payload[i])<<8 | int(payload[i+1])
			i += 2
			if l <= 0 || i+l > len(payload) {
				break
			}
			out = append(out, payload[i:i+l])
			i += l
		}
		return out
	case t == 28: // FU-A
		if len(payload) < 2 {
			return nil
		}
		hdr := payload[1]
		start := hdr&0x80 != 0
		end := hdr&0x40 != 0
		nt := hdr & 0x1f
		if start {
			d.fu = append([]byte{(payload[0] & 0xe0) | nt}, payload[2:]...)
			d.fuType = nt
		} else if d.fu != nil {
			d.fu = append(d.fu, payload[2:]...)
		}
		if end && d.fu != nil {
			nal := d.fu
			d.fu = nil
			return [][]byte{nal}
		}
		return nil
	default:
		return nil
	}
}
