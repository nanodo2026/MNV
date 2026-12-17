package main

// External RTSP camera source for motion detection and clip recording.
//
// When an RTSP source is configured and enabled, the motion detector
// pulls frames from that RTSP stream instead of the on-board MIPI
// camera, and clips are recorded from the same stream (H.264 stream
// copy, no re-encode). An optional record_url splits the two jobs:
// detection keeps reading the light sub-stream (url) while clips are
// stream-copied from the full-resolution main stream (record_url).
// Recording never decodes, so the main stream costs the board almost
// nothing; snapshots still come from the sub-stream, because decoding
// 1080p on this board runs out of memory. The MIPI pipeline is left untouched and keeps
// serving the web video page. Detection, alarm rules and clip storage
// are identical for both sources: only motion triggers an alarm.
//
// Config lives in /mnt/UDISK/nanodo-rtsp.json and is managed through
// the rtsp.set / rtsp.get device-link commands.

import (
	"encoding/json"
	"log"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const rtspConfigPath = "/mnt/UDISK/nanodo-rtsp.json"

type rtspConfig struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url"`
	// DetectorSource is the explicit motion-detector input switch:
	// "mipi" (on-board camera, the normal setting) or "rtsp" (external
	// camera, experiment). Absent in old config files; derived from
	// Enabled on load. Enabled is kept in sync (enabled == source rtsp).
	DetectorSource string `json:"detector_source,omitempty"`
	// RecordURL, when set, is the stream clips are recorded from
	// (typically the camera's 1080p main stream) while detection
	// keeps using URL (the sub-stream). Empty = record from URL.
	RecordURL string `json:"record_url,omitempty"`
}

var rtspCfg atomic.Pointer[rtspConfig]

func init() {
	rtspCfg.Store(&rtspConfig{})
	b, err := os.ReadFile(rtspConfigPath)
	if err != nil {
		return
	}
	var c rtspConfig
	if json.Unmarshal(b, &c) == nil {
		normalizeDetectorSource(&c)
		rtspCfg.Store(&c)
		log.Printf("RTSP: source loaded detector_source=%s host=%s", c.DetectorSource, rtspHostPort(c.URL))
	}
}

// normalizeDetectorSource fills DetectorSource from the legacy Enabled
// flag when absent/invalid, forces mipi when no RTSP URL is configured,
// and keeps Enabled in sync.
func normalizeDetectorSource(c *rtspConfig) {
	switch c.DetectorSource {
	case "mipi", "rtsp":
	default:
		if c.Enabled {
			c.DetectorSource = "rtsp"
		} else {
			c.DetectorSource = "mipi"
		}
	}
	if c.DetectorSource == "rtsp" && c.URL == "" {
		c.DetectorSource = "mipi"
	}
	c.Enabled = c.DetectorSource == "rtsp"
}

// detectorSource reports the active motion-detector input: "rtsp" only
// when the switch selects it and a URL is configured, else "mipi".
func detectorSource() string {
	c := rtspCfg.Load()
	if c != nil && c.DetectorSource == "rtsp" && c.URL != "" {
		return "rtsp"
	}
	return "mipi"
}

// saveRTSPConfig persists the config (0600) and publishes it. Returns an
// error reply map on failure, nil on success.
func saveRTSPConfig(c *rtspConfig) map[string]any {
	c.Enabled = c.DetectorSource == "rtsp"
	b, _ := json.Marshal(c)
	if err := os.WriteFile(rtspConfigPath, b, 0600); err != nil {
		return museErr("save rtsp config: " + err.Error())
	}
	rtspCfg.Store(c)
	log.Printf("RTSP: source set detector_source=%s host=%s", c.DetectorSource, rtspHostPort(c.URL))
	return nil
}

// rtspMode returns the configured RTSP URL when RTSP detection is on.
func rtspMode() (string, bool) {
	c := rtspCfg.Load()
	if c == nil || detectorSource() != "rtsp" {
		return "", false
	}
	return c.URL, true
}

// rtspRecordMode returns the stream clips should be recorded from:
// record_url when configured, else the detection stream.
func rtspRecordMode() (string, bool) {
	c := rtspCfg.Load()
	if c == nil || detectorSource() != "rtsp" {
		return "", false
	}
	if c.RecordURL != "" {
		return c.RecordURL, true
	}
	return c.URL, true
}

func rtspHostPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Port() == "" {
		return net.JoinHostPort(u.Hostname(), "554")
	}
	return u.Host
}

func waitRTSPHost(raw string) bool {
	target := rtspHostPort(raw)
	if target == "" {
		return false
	}
	for i := 0; i < 20; i++ {
		c, e := net.DialTimeout("tcp", target, 300*time.Millisecond)
		if e == nil {
			c.Close()
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func rtspMaskedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if u.User != nil {
		u.User = url.UserPassword(u.User.Username(), "***")
	}
	return u.String()
}

func museRTSPSet(params map[string]any) map[string]any {
	c := *rtspCfg.Load()
	if v, ok := params["url"].(string); ok {
		if v == "" {
			// Clearing the URL: RTSP detection cannot stay selected.
			c.URL = ""
			if c.DetectorSource == "rtsp" {
				c.DetectorSource = "mipi"
			}
		} else {
			if !strings.HasPrefix(v, "rtsp://") {
				return museErr("url must start with rtsp://")
			}
			c.URL = v
			c.DetectorSource = "rtsp"
		}
	}
	if v, ok := params["record_url"].(string); ok {
		if v != "" && !strings.HasPrefix(v, "rtsp://") {
			return museErr("record_url must start with rtsp://")
		}
		c.RecordURL = v // empty string clears dual-stream recording
	}
	if v, ok := params["enabled"].(bool); ok {
		if v {
			c.DetectorSource = "rtsp"
		} else {
			c.DetectorSource = "mipi"
		}
	}
	if c.DetectorSource == "rtsp" && c.URL == "" {
		return museErr("no rtsp url configured")
	}
	if errReply := saveRTSPConfig(&c); errReply != nil {
		return errReply
	}
	return museOK(map[string]any{
		"enabled":         c.Enabled,
		"detector_source": c.DetectorSource,
		"url":             rtspMaskedURL(c.URL),
		"record_url":      rtspMaskedURL(c.RecordURL),
		"source":          rtspSourceName(),
	})
}

func rtspSourceName() string {
	return detectorSource()
}

func museRTSPGet() map[string]any {
	c := rtspCfg.Load()
	return museOK(map[string]any{
		"enabled":         c.Enabled,
		"detector_source": detectorSource(),
		"url":             rtspMaskedURL(c.URL),
		"record_url":      rtspMaskedURL(c.RecordURL),
		"source":          rtspSourceName(),
	})
}

// museDetectorGet reports the detector-source switch without credentials.
func museDetectorGet() map[string]any {
	c := rtspCfg.Load()
	return museOK(map[string]any{
		"source":          detectorSource(),
		"rtsp_configured": c != nil && c.URL != "",
		"record_url_set":  c != nil && c.RecordURL != "",
	})
}

// museDetectorSet flips the detector-source switch (mipi | rtsp). The
// detector picks the change up live via its config watchdog.
func museDetectorSet(params map[string]any) map[string]any {
	v, ok := params["source"].(string)
	if !ok {
		return museErr("source is required (mipi or rtsp)")
	}
	v = strings.ToLower(strings.TrimSpace(v))
	if v != "mipi" && v != "rtsp" {
		return museErr("source must be mipi or rtsp")
	}
	c := *rtspCfg.Load()
	if v == "rtsp" && c.URL == "" {
		return museErr("no rtsp url configured; set one with rtsp.set first")
	}
	c.DetectorSource = v
	if errReply := saveRTSPConfig(&c); errReply != nil {
		return errReply
	}
	return museDetectorGet()
}

// spsDimensions parses an H.264 SPS NAL unit (without start code) and
// returns the coded picture size in pixels, honouring frame cropping.
func spsDimensions(sps []byte) (int, int, bool) {
	if len(sps) < 4 {
		return 0, 0, false
	}
	rbsp := make([]byte, 0, len(sps))
	zeros := 0
	for _, b := range sps[1:] {
		if zeros >= 2 && b == 0x03 {
			zeros = 0
			continue
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		rbsp = append(rbsp, b)
	}
	br := &bitReader{b: rbsp}
	profileIDC := br.u(8)
	br.u(8)
	br.u(8)
	br.ue()
	chromaFormat := uint32(1)
	if profileIDC == 100 || profileIDC == 110 || profileIDC == 122 || profileIDC == 244 ||
		profileIDC == 44 || profileIDC == 83 || profileIDC == 86 || profileIDC == 118 ||
		profileIDC == 128 || profileIDC == 138 || profileIDC == 139 || profileIDC == 134 || profileIDC == 135 {
		chromaFormat = br.ue()
		if chromaFormat == 3 {
			br.u(1)
		}
		br.ue()
		br.ue()
		br.u(1)
		if br.u(1) == 1 {
			n := 8
			if chromaFormat == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if br.u(1) == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := 8, 8
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + int(br.se()) + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	br.ue()
	pocType := br.ue()
	if pocType == 0 {
		br.ue()
	} else if pocType == 1 {
		br.u(1)
		br.se()
		br.se()
		n := br.ue()
		for i := uint32(0); i < n; i++ {
			br.se()
		}
	}
	br.ue()
	br.u(1)
	widthMbs := br.ue() + 1
	heightMap := br.ue() + 1
	frameMbsOnly := br.u(1)
	if frameMbsOnly == 0 {
		br.u(1)
	}
	br.u(1)
	cropL, cropR, cropT, cropB := uint32(0), uint32(0), uint32(0), uint32(0)
	if br.u(1) == 1 {
		cropL = br.ue()
		cropR = br.ue()
		cropT = br.ue()
		cropB = br.ue()
	}
	if br.err {
		return 0, 0, false
	}
	subW, subH := uint32(2), uint32(2)
	if chromaFormat == 0 {
		subW, subH = 1, 2
	} else if chromaFormat == 2 {
		subW, subH = 2, 1
	} else if chromaFormat == 3 {
		subW, subH = 1, 1
	}
	cropUnitX := subW
	cropUnitY := subH * (2 - frameMbsOnly)
	w := int(widthMbs*16 - (cropL+cropR)*cropUnitX)
	h := int((2-frameMbsOnly)*heightMap*16 - (cropT+cropB)*cropUnitY)
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

type bitReader struct {
	b   []byte
	pos int
	err bool
}

func (r *bitReader) u(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		if r.pos/8 >= len(r.b) {
			r.err = true
			return 0
		}
		bit := (r.b[r.pos/8] >> (7 - uint(r.pos%8))) & 1
		v = v<<1 | uint32(bit)
		r.pos++
	}
	return v
}

func (r *bitReader) ue() uint32 {
	zeros := 0
	for {
		if r.u(1) == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			r.err = true
			return 0
		}
	}
	if zeros == 0 {
		return 0
	}
	return (1<<uint(zeros) - 1) + r.u(zeros)
}

func (r *bitReader) se() int32 {
	v := r.ue()
	if v%2 == 0 {
		return -int32(v / 2)
	}
	return int32((v + 1) / 2)
}
