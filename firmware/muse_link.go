package main

// Muse device-link client (Release Two build -4, steps 1-3).
//
// Minimal Go implementation of the official Muse Gadgets Linux SDK session:
// pairing-state load, device-token refresh, fetch_vms, WSS + Noise XX,
// POST /link-control, link.register, and the device.health command.
// Mirrors musegadget service.py / muse_api.py / link_client.py behaviour.
//
// State lives in /mnt/UDISK/musegadget-state/ (identity.json, pairing.json,
// sdk_token) in the SDK's own JSON formats, copied there by the pairing
// step. Missing or invalid state: log and idle-retry; this code never
// crashes or blocks the main program. Token values are never logged.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"nhooyr.io/websocket"
)

const (
	museLinkVersion        = "0.1.0"
	museDefaultStateDir    = "/mnt/UDISK/musegadget-state"
	museDefaultAPIBase     = "https://api.muse.ai"
	museDefaultNoiseHost   = "hatch.metaaivm.com"
	museModelID            = "muse-gadget-linux"
	museModelName          = "Linux gadget"
	museTokenRefreshAge    = 3 * time.Hour
	museTokenRetryInterval = 300 * time.Second
	museUnpairedPoll       = 30 * time.Second
	museBackoffBase        = 2 * time.Second
	museBackoffMax         = 60 * time.Second
	museAuthBackoffFloor   = 15 * time.Second
	museHealthySession     = 30 * time.Second
	museHealthyReconnect   = 1 * time.Second
	museHandshakeTimeout   = 20 * time.Second
	musePingInterval       = 20 * time.Second
	museMaxControlBytes    = 256 * 1024
	museChatPath           = "/chat/stream"
	museAppID              = "musegadget"
	museRequestTimeout     = 60 * time.Second
	museMaxResponseBytes   = 1024 * 1024
	museResetCancelled     = 1 // ResetCode.CANCELLED
	museMaxInboundMessage  = 4 * 1024 * 1024
	museWSReadLimit        = 128 * 1024
)

var (
	museMACRe      = regexp.MustCompile(`^[0-9a-f]{2}(:[0-9a-f]{2}){5}$`)
	museNodeIDRe   = regexp.MustCompile(`^[a-z]+-[0-9a-f]{6}$`)
	museSDKTokenRe = regexp.MustCompile(`^mgst_[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$`)
)

type musePairing struct {
	AccessToken        string  `json:"access_token"`
	RefreshToken       string  `json:"refresh_token"`
	TokenType          string  `json:"token_type,omitempty"`
	Username           string  `json:"username,omitempty"`
	APIURL             string  `json:"api_url,omitempty"`
	APIURLv2           string  `json:"api_url_v2,omitempty"`
	NoiseHost          string  `json:"noise_host,omitempty"`
	AccessTokenSavedAt float64 `json:"access_token_saved_at,omitempty"`
	SDKTokenHint       string  `json:"sdk_token_hint,omitempty"`
	NodeID             string  `json:"node_id,omitempty"`
}

type museLinkState struct {
	dir      string
	mac      string
	nodeID   string
	sdkToken string
	pairing  *musePairing
}

func museStateDir() string {
	if d := os.Getenv("MUSEGADGET_STATE_DIR"); d != "" {
		return d
	}
	return museDefaultStateDir
}

func museLoadJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// museLoadState reads identity + pairing + sdk_token. It returns an error
// (never partial credentials) when anything required is missing/invalid.
func museLoadState() (*museLinkState, error) {
	dir := museStateDir()
	var identity struct {
		MAC string `json:"mac"`
	}
	if err := museLoadJSONFile(filepath.Join(dir, "identity.json"), &identity); err != nil {
		return nil, fmt.Errorf("identity.json: %w", err)
	}
	if !museMACRe.MatchString(identity.MAC) {
		return nil, errors.New("identity.json: invalid mac")
	}
	var pairing musePairing
	if err := museLoadJSONFile(filepath.Join(dir, "pairing.json"), &pairing); err != nil {
		return nil, fmt.Errorf("pairing.json: %w", err)
	}
	if strings.TrimSpace(pairing.AccessToken) == "" || strings.TrimSpace(pairing.RefreshToken) == "" {
		return nil, errors.New("pairing.json: missing device tokens")
	}
	if pairing.AccessTokenSavedAt < 0 || math.IsNaN(pairing.AccessTokenSavedAt) || math.IsInf(pairing.AccessTokenSavedAt, 0) {
		return nil, errors.New("pairing.json: invalid token timestamp")
	}
	suffix := strings.ReplaceAll(identity.MAC, ":", "")
	suffix = suffix[len(suffix)-6:]
	nodeID := "homelink-" + suffix
	if museNodeIDRe.MatchString(pairing.NodeID) {
		nodeID = pairing.NodeID
	}
	st := &museLinkState{dir: dir, mac: identity.MAC, nodeID: nodeID, pairing: &pairing}
	if raw, err := os.ReadFile(filepath.Join(dir, "sdk_token")); err == nil {
		tok := strings.TrimSpace(string(raw))
		if tok != "" {
			if !museSDKTokenRe.MatchString(tok) {
				return nil, errors.New("sdk_token: invalid format")
			}
			st.sdkToken = tok
		}
	}
	return st, nil
}

func museSavePairing(st *museLinkState) error {
	if err := os.MkdirAll(st.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st.pairing, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(st.dir, "pairing.json")
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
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
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func museAPIRoot(st *museLinkState) string {
	root := st.pairing.APIURLv2
	if root == "" {
		root = museDefaultAPIBase
	}
	return strings.TrimRight(root, "/")
}

func museUserAgent() string {
	arch := runtime.GOARCH
	if arch == "arm" {
		arch = "armv7l"
	}
	details := []string{}
	if raw, err := os.ReadFile("/proc/device-tree/model"); err == nil {
		model := strings.Trim(strings.ReplaceAll(string(raw), "\x00", ""), " \t\r\n")
		if model != "" {
			details = append(details, model)
		}
	}
	details = append(details, "Linux "+arch)
	return fmt.Sprintf("musegadget/%s (%s)", museLinkVersion, strings.Join(details, "; "))
}

// museTLSConfig: system roots, plus an optional CA PEM at
// <state dir>/ca.pem (pairing step may ship one for boards whose root store
// is empty). Never InsecureSkipVerify.
func museTLSConfig(st *museLinkState) (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	caPath := filepath.Join(st.dir, "ca.pem")
	if raw, err := os.ReadFile(caPath); err == nil {
		if !pool.AppendCertsFromPEM(raw) {
			return nil, errors.New("ca.pem: no certificates parsed")
		}
		log.Println("MUSELINK: using CA bundle from state dir")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
}

func museHTTPClient(st *museLinkState) (*http.Client, error) {
	tlsCfg, err := museTLSConfig(st)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}, nil
}

// museRefreshToken rotates the device token pair. Returns (status, error);
// status 401 means the pairing was revoked. Mirrors muse_api.refresh_device_token.
func museRefreshToken(ctx context.Context, client *http.Client, st *museLinkState) (int, error) {
	raw := st.pairing.RefreshToken
	if i := strings.LastIndex(raw, ":"); i >= 0 {
		raw = raw[i+1:]
	}
	body := map[string]any{"device_id": st.nodeID}
	if st.sdkToken != "" {
		body["sdk_token"] = st.sdkToken
	}
	rawBody, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, museAPIRoot(st)+"/device_token/refresh", bytes.NewReader(rawBody))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer hatch_refresh:"+raw)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", museUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("token refresh: HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return resp.StatusCode, err
	}
	if payload, ok := parsed["payload"].(map[string]any); ok {
		parsed = payload
	}
	access, _ := parsed["access_token"].(string)
	refresh, _ := parsed["refresh_token"].(string)
	if access == "" || refresh == "" {
		return resp.StatusCode, errors.New("token refresh: response missing tokens")
	}
	st.pairing.AccessToken = access
	st.pairing.RefreshToken = refresh
	st.pairing.AccessTokenSavedAt = float64(time.Now().Unix())
	if err := museSavePairing(st); err != nil {
		return resp.StatusCode, fmt.Errorf("token refresh: save pairing: %w", err)
	}
	log.Println("MUSELINK: device token rotated")
	return resp.StatusCode, nil
}

type museVM struct {
	URL       string
	AuthToken string
	Name      string
	ID        string
	IsDefault bool
}

// museFetchVMs mirrors muse_api.fetch_vms_with_status.
func museFetchVMs(ctx context.Context, client *http.Client, st *museLinkState) ([]museVM, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, museAPIRoot(st)+"/fetch_vms", nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+st.pairing.AccessToken)
	req.Header.Set("X-API-Version", "1.0.0")
	req.Header.Set("User-Agent", museUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("VM fetch: HTTP %d", resp.StatusCode)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, resp.StatusCode, err
	}
	if parsed["error_title"] != nil || parsed["backend_error_code"] != nil {
		return nil, resp.StatusCode, errors.New("VM fetch: API error")
	}
	list, ok := parsed["vm_list"].([]any)
	if !ok {
		return nil, resp.StatusCode, errors.New("VM fetch: missing vm_list")
	}
	var vms []museVM
	for _, item := range list {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		vmURL, _ := entry["vm_ws_url"].(string)
		if vmURL == "" {
			vmURL, _ = entry["vm_url"].(string)
		}
		tok, _ := entry["vm_auth_token"].(string)
		if vmURL == "" || tok == "" {
			continue
		}
		name, _ := entry["vm_name"].(string)
		id, _ := entry["vm_id"].(string)
		def, _ := entry["default"].(bool)
		vms = append(vms, museVM{URL: vmURL, AuthToken: tok, Name: name, ID: id, IsDefault: def})
	}
	return vms, resp.StatusCode, nil
}

func musePickVM(vms []museVM) *museVM {
	for i := range vms {
		if vms[i].IsDefault {
			return &vms[i]
		}
	}
	if len(vms) > 0 {
		return &vms[0]
	}
	return nil
}

func museUUID4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]))
}

func museHostname() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "nanodo"
	}
	return h
}

// museHealthPayload mirrors executor.device_health().
func museHealthPayload() map[string]any {
	health := map[string]any{
		"version":  museLinkVersion,
		"hostname": museHostname(),
	}
	if raw, err := os.ReadFile("/proc/uptime"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) > 0 {
			if up, err := strconv.ParseFloat(fields[0], 64); err == nil {
				health["uptime_s"] = int64(up)
			}
		}
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 3 {
			load := make([]float64, 3)
			ok := true
			for i := 0; i < 3; i++ {
				v, err := strconv.ParseFloat(fields[i], 64)
				if err != nil {
					ok = false
					break
				}
				load[i] = math.Round(v*100) / 100
			}
			if ok {
				health["load"] = load
			}
		}
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		mem := map[string]int64{}
		for _, line := range strings.Split(string(raw), "\n") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				continue
			}
			fields := strings.Fields(parts[1])
			if len(fields) > 0 {
				if v, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
					mem[strings.TrimSpace(parts[0])] = v
				}
			}
		}
		total, okT := mem["MemTotal"]
		avail, okA := mem["MemAvailable"]
		if okT && okA {
			health["memory_mb"] = map[string]any{"total": total / 1024, "available": avail / 1024}
		}
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/", &stat); err == nil {
		total := float64(stat.Bsize) * float64(stat.Blocks)
		free := float64(stat.Bsize) * float64(stat.Bavail)
		health["disk_gb"] = map[string]any{
			"total": math.Round(total/1e9*10) / 10,
			"free":  math.Round(free/1e9*10) / 10,
		}
	}
	if raw, err := os.ReadFile("/sys/class/thermal/thermal_zone0/temp"); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64); err == nil {
			health["temperature_c"] = v / 1000
		}
	}
	if raw, err := os.ReadFile("/proc/device-tree/model"); err == nil {
		model := strings.Trim(string(raw), "\x00\n")
		if model != "" {
			health["model"] = model
		}
	}
	// Local-compute flag state (frank, 2026-12-14): franky verifies
	// the single-task mutual exclusion from device.health.
	busy, owner, held := localComputeState()
	health["local_compute_busy"] = busy
	health["local_compute_owner"] = owner
	health["local_compute_held_s"] = int64(held.Seconds())
	health["gauge_active"] = busy && owner == "gauge"
	return health
}

func museRegisterMessage(st *museLinkState, registerID string) map[string]any {
	return map[string]any{
		"type":   "req",
		"id":     registerID,
		"method": "link.register",
		"params": map[string]any{
			"node_id":             st.nodeID,
			"display_name":        museHostname(),
			"platform":            "linux",
			"version":             museLinkVersion,
			"device_family":       "gadget",
			"model_id":            museModelID,
			"metadata":            map[string]any{"model_name": museModelName},
			"is_wakeup_supported": false,
			"commands_v2": map[string]any{
				"system.run": map[string]any{
					"description": "Run a shell command on this Linux device with bash and return its stdout, stderr and exit code. Output over 96 KiB per stream is truncated.",
					"required": map[string]any{
						"command": map[string]any{"type": "string", "description": "Shell command line to run."},
					},
					"optional": map[string]any{
						"cwd":        map[string]any{"type": "string", "description": "Working directory. Default: the account's home."},
						"timeout_ms": map[string]any{"type": "integer", "description": "Kill the command after this long. Default 120000, max 600000."},
					},
					"timeout_ms": 605000,
				},
				"file.read": map[string]any{
					"description": "Read up to 64 KiB of a file, base64-encoded. Call again with next_offset until eof.",
					"required": map[string]any{
						"path": map[string]any{"type": "string", "description": "Absolute path."},
					},
					"optional": map[string]any{
						"offset": map[string]any{"type": "integer", "description": "Byte offset. Default 0."},
						"limit":  map[string]any{"type": "integer", "description": "Max bytes, up to 65536."},
					},
				},
				"file.write": map[string]any{
					"description": "Write a file in chunks of up to 64 KiB (base64). Start at offset 0, send chunks in order, and set final=true on the last one; the file is replaced atomically, and only if sha256 (when given) matches.",
					"required": map[string]any{
						"path":     map[string]any{"type": "string", "description": "Absolute destination path."},
						"data_b64": map[string]any{"type": "string", "description": "This chunk's bytes, base64-encoded."},
					},
					"optional": map[string]any{
						"offset":         map[string]any{"type": "integer", "description": "Byte offset of this chunk. Default 0."},
						"final":          map[string]any{"type": "boolean", "description": "True on the last chunk. Default false."},
						"sha256":         map[string]any{"type": "string", "description": "Hex SHA-256 of the whole file, checked on the final chunk."},
						"create_parents": map[string]any{"type": "boolean", "description": "Create missing parent directories. Default false."},
						"overwrite":      map[string]any{"type": "boolean", "description": "Replace an existing file. Default true."},
					},
				},
				"device.health": map[string]any{
					"description": "Device status: uptime, load, memory, disk, temperature, software version.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"oled.text": map[string]any{
					"description": "Show text on the board OLED screen for about 10 seconds.",
					"required": map[string]any{
						"text": map[string]any{"type": "string", "description": "Text to display: 1-64 printable ASCII characters."},
					},
					"optional": map[string]any{},
				},
				"speaker.play": map[string]any{
					"description": "Play a WAV file on the board speaker. The file must already exist on the board (write it first with file.write). Format: PCM 16-bit mono, 16000 Hz, up to 12 seconds.",
					"required": map[string]any{
						"path": map[string]any{"type": "string", "description": "Absolute path of the wav file on the board."},
					},
					"optional": map[string]any{},
				},
				"motion.arm": map[string]any{
					"description": "Arm the on-board motion detector: start watching for motion and recording 10-second clips on the board.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"motion.disarm": map[string]any{
					"description": "Disarm the on-board motion detector: stop motion watching.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"duty.set": map[string]any{
					"description": "Set the board ON DUTY or off duty. A board with an assigned job is on duty, the same level as ARM: while on duty, WebRTC video starts are rejected on_duty and the web page greys Connect until duty is closed. Turning duty off suspends the job (gauge.read answers duty_off) and frees video; turning it on resumes the job. Persists across restarts.",
					"required": map[string]any{
						"on": map[string]any{"type": "boolean", "description": "True = on duty, false = off duty."},
					},
					"optional": map[string]any{
						"job": map[string]any{"type": "string", "description": "Job name shown on the web page badge, e.g. gauge. Empty keeps the current job name."},
					},
				},
				"duty.get": map[string]any{
					"description": "Read the duty state: on/off, job name, and whether a local compute task currently holds the board.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"camera.snapshot": map[string]any{
					"description": "Take a 640x480 photo now and return it as a base64 JPEG (upright). Works whether motion detection is armed or not; briefly switches the camera to the video profile and restores it afterwards.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"quality": map[string]any{"type": "integer", "description": "JPEG quality 30-95. Default 85."},
					},
					"timeout_ms": 120000,
				},
				"camera.record": map[string]any{
					"description": "Record a video clip on the board now (640x480 from the on-board camera, or the RTSP camera stream when RTSP mode is on). Returns immediately with the clip name. Motion clips announce themselves in chat; manual clips do not. Fetch clips with file.read.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"seconds": map[string]any{"type": "integer", "description": "Clip length in seconds, 1-300. Default 10."},
					},
				},
				"gauge.read": map[string]any{
					"description": "Read a needle gauge (e.g. temperature/humidity dial) with the on-board camera. Single-task rule: the read sets the local-compute flag before capture, WebRTC video starts are rejected while it is set, and the flag clears only after the result JSON and frame JPEG are saved under /mnt/UDISK/nanodo-gauge/. Rejected with task_busy while a WebRTC session or recording is active, and with duty_off while the board is off duty (see duty.set). Motion detection pauses for the read and is restored after. Calibration (dial centre cx,cy, needle band r0,r1, needle angles a_min/a_max in degrees 0=east CCW at values v_min/v_max) may be passed per call and is persisted; without it the last saved calibration is used. Optional threshold / threshold_low: crossing one marks over_threshold and sounds a local alarm beep.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"cx":            map[string]any{"type": "number", "description": "Dial centre x in frame pixels."},
						"cy":            map[string]any{"type": "number", "description": "Dial centre y in frame pixels."},
						"r0":            map[string]any{"type": "number", "description": "Needle scan inner radius, pixels."},
						"r1":            map[string]any{"type": "number", "description": "Needle scan outer radius, pixels."},
						"a_min":         map[string]any{"type": "number", "description": "Needle angle in degrees (0=east, CCW) at v_min."},
						"a_max":         map[string]any{"type": "number", "description": "Needle angle in degrees (0=east, CCW) at v_max."},
						"v_min":         map[string]any{"type": "number", "description": "Scale value at a_min."},
						"v_max":         map[string]any{"type": "number", "description": "Scale value at a_max."},
						"threshold":     map[string]any{"type": "number", "description": "High alarm threshold: reading above it sets over_threshold and beeps locally."},
						"threshold_low": map[string]any{"type": "number", "description": "Low alarm threshold: reading below it sets over_threshold and beeps locally."},
						"quality":       map[string]any{"type": "integer", "description": "JPEG quality 30-95. Default 85."},
					},
					"timeout_ms": 120000,
				},
				"gauge.calibrate": map[string]any{
					"description": "Save the gauge calibration (cx,cy,r0,r1,a_min,a_max,v_min,v_max) used by gauge.read when no per-call calibration is given. Stored on the board at /mnt/UDISK/nanodo-gauge.json.",
					"required": map[string]any{
						"cx":    map[string]any{"type": "number", "description": "Dial centre x in frame pixels."},
						"cy":    map[string]any{"type": "number", "description": "Dial centre y in frame pixels."},
						"r0":    map[string]any{"type": "number", "description": "Needle scan inner radius, pixels."},
						"r1":    map[string]any{"type": "number", "description": "Needle scan outer radius, pixels."},
						"a_min": map[string]any{"type": "number", "description": "Needle angle in degrees (0=east, CCW) at v_min."},
						"a_max": map[string]any{"type": "number", "description": "Needle angle in degrees (0=east, CCW) at v_max."},
						"v_min": map[string]any{"type": "number", "description": "Scale value at a_min."},
						"v_max": map[string]any{"type": "number", "description": "Scale value at a_max."},
					},
					"optional": map[string]any{},
				},
				"rtsp.set": map[string]any{
					"description": "Set the external RTSP camera used for motion detection and clip recording. Giving a url enables RTSP mode; set enabled=false to return detection to the on-board camera. The stream must be H.264 (a sub-stream is recommended). Optional record_url (e.g. the 1080p main stream) makes clips record from that stream while detection keeps using url; recording is stream-copy, no decode. Set record_url to an empty string to record from url again.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"url":        map[string]any{"type": "string", "description": "Detection RTSP URL, e.g. rtsp://admin:password@192.168.1.64:554/Streaming/Channels/102"},
						"record_url": map[string]any{"type": "string", "description": "Optional recording RTSP URL, e.g. rtsp://admin:password@192.168.1.64:554/Streaming/Channels/101. Empty string clears it."},
						"enabled":    map[string]any{"type": "boolean", "description": "Turn RTSP mode on or off. Default true when a url is given."},
					},
				},
				"rtsp.get": map[string]any{
					"description": "Read the current RTSP camera setting and which source motion detection uses (rtsp or mipi).",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"detector.set": map[string]any{
					"description": "Switch the motion detector input between the on-board MIPI camera (normal) and the external RTSP camera (experiment). Takes effect live and persists across restarts. Switching to rtsp requires a configured RTSP url (see rtsp.set).",
					"required": map[string]any{
						"source": map[string]any{"type": "string", "description": "Detector input: mipi or rtsp."},
					},
					"optional": map[string]any{},
				},
				"detector.get": map[string]any{
					"description": "Read the detector-source switch: current source (mipi or rtsp), whether an RTSP url is configured, and whether a separate record_url is set.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"drive.config": map[string]any{
					"description": "Set the Google OAuth client credentials used for Drive uploads. Values are stored on the board only and never returned; the reply only confirms which fields are set. Changing the client clears any stored authorization.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"client_id":     map[string]any{"type": "string", "description": "Google OAuth client ID (TVs and Limited Input devices type)."},
						"client_secret": map[string]any{"type": "string", "description": "Google OAuth client secret."},
					},
				},
				"drive.auth": map[string]any{
					"description": "Start Google Drive authorization (limited-input device flow). Returns a user_code and verification_url for frank to approve on his phone; the board polls in the background and stores the refresh token. Needs drive.config first.",
					"required":    map[string]any{},
					"optional": map[string]any{
						"force": map[string]any{"type": "boolean", "description": "Re-authorize even when already connected. Default false."},
					},
					"timeout_ms": 60000,
				},
				"drive.status": map[string]any{
					"description": "Google Drive upload status: connected or not, authorization state, TLS probe result, and the last upload. Never returns credentials.",
					"required":    map[string]any{},
					"optional":    map[string]any{},
				},
				"drive.upload": map[string]any{
					"description": "Upload a board file (e.g. a large clip) to frank's Google Drive folder nanodo-clips using a resumable upload. Runs in the background; poll drive.upload_status. A completion message is posted to chat when done. The local file is never deleted.",
					"required": map[string]any{
						"path": map[string]any{"type": "string", "description": "Absolute path of the file on the board."},
					},
					"optional": map[string]any{},
				},
				"drive.upload_status": map[string]any{
					"description": "Status of a Drive upload: state, bytes sent, total, Drive file id, md5, duration, error.",
					"required": map[string]any{
						"upload_id": map[string]any{"type": "string", "description": "Upload id returned by drive.upload."},
					},
					"optional": map[string]any{},
				},
			},
		},
	}
}

func museEncodeControlMessage(msg map[string]any) ([]byte, error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(data))
	binary.LittleEndian.PutUint32(out, uint32(len(data)))
	copy(out[4:], data)
	return out, nil
}

// museMessageDecoder splits the control stream into length-prefixed JSON
// messages (link_client.MessageDecoder).
type museMessageDecoder struct {
	buf []byte
}

func (d *museMessageDecoder) feed(data []byte) ([]map[string]any, error) {
	d.buf = append(d.buf, data...)
	if len(d.buf) > museMaxInboundMessage+4 {
		return nil, errors.New("muse link: control buffer too large")
	}
	var messages []map[string]any
	for len(d.buf) >= 4 {
		length := binary.LittleEndian.Uint32(d.buf)
		if length > museMaxInboundMessage {
			return nil, fmt.Errorf("muse link: inbound message too large: %d", length)
		}
		if uint64(len(d.buf)) < 4+uint64(length) {
			break
		}
		raw := d.buf[4 : 4+length]
		d.buf = append([]byte{}, d.buf[4+length:]...)
		if len(raw) == 0 {
			continue // keepalive
		}
		var msg map[string]any
		if err := json.Unmarshal(raw, &msg); err != nil {
			log.Printf("MUSELINK: dropping malformed control message (%d bytes)", length)
			continue
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

type museOutcome int

const (
	museOutcomeClosed museOutcome = iota
	museOutcomeAuthRejected
	museOutcomeForbidden
	museOutcomeUnpaired
)

func (o museOutcome) String() string {
	switch o {
	case museOutcomeAuthRejected:
		return "auth_rejected"
	case museOutcomeForbidden:
		return "forbidden"
	case museOutcomeUnpaired:
		return "unpaired"
	default:
		return "closed"
	}
}

type museSession struct {
	st           *museLinkState
	vm           *museVM
	ws           *websocket.Conn
	transport    *museTransport
	sendMu       sync.Mutex
	streamID     int64
	registerID   string
	registeredAt time.Time
	invokeSem    chan struct{}
	reqMu        sync.Mutex
	requests     map[int64]*musePendingRequest
}

// sendFramesLocked writes pre-encrypted frames; caller must hold sendMu so
// encryption order and wire order can never diverge (Noise nonce safety,
// mirroring link_client._send_encrypted).
func (s *museSession) sendFramesLocked(frames [][]byte) error {
	for _, frame := range frames {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := s.ws.Write(ctx, websocket.MessageBinary, frame)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *museSession) sendControl(msg map[string]any) error {
	encoded, err := museEncodeControlMessage(msg)
	if err != nil {
		return err
	}
	if len(encoded) > museMaxControlBytes {
		return errors.New("muse link: control message exceeds 256 KiB budget")
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	frames, err := s.transport.encryptBodyChunk(s.streamID, encoded, false)
	if err != nil {
		return err
	}
	return s.sendFramesLocked(frames)
}

// ---- Device-originated requests (send-user-msg) ----
//
// Mirrors link_client._Request/_request/send_chat: a device-originated
// HTTP-like request rides its own Noise stream; the VM answers with an
// ApplicationResponse head plus optional BodyChunks. POST /chat/stream
// posts a user message to Muse as coming from this device.

type museRequestResult struct {
	status int32
	body   []byte
	err    error
}

type musePendingRequest struct {
	done     chan museRequestResult
	status   int32
	body     []byte
	finished bool
}

func (p *musePendingRequest) fail(err error) {
	if !p.finished {
		p.finished = true
		p.done <- museRequestResult{err: err}
	}
}

func (p *musePendingRequest) appendBody(data []byte, ended bool) {
	if len(p.body)+len(data) > museMaxResponseBytes {
		p.fail(errors.New("response too large"))
		return
	}
	p.body = append(p.body, data...)
	if ended {
		p.finished = true
		p.done <- museRequestResult{status: p.status, body: p.body}
	}
}

// onFrame consumes one frame for this request. Called with reqMu held.
func (p *musePendingRequest) onFrame(frame *museServiceFrame) {
	if p.finished {
		return
	}
	switch frame.Kind {
	case museFrameReset:
		p.fail(fmt.Errorf("stream reset: %s", frame.Reset.Reason))
	case museFrameResponse:
		if p.status != 0 || frame.Response.Status < 100 || frame.Response.Status > 599 {
			p.fail(errors.New("invalid or duplicate response head"))
			return
		}
		p.status = frame.Response.Status
		p.appendBody(frame.Response.Body, frame.Response.EndBody)
	case museFrameBodyChunk:
		if p.status == 0 {
			p.fail(errors.New("response body before head"))
			return
		}
		p.appendBody(frame.Chunk.Data, frame.Chunk.EndBody)
	default:
		p.fail(errors.New("unexpected frame on request stream"))
	}
}

func (s *museSession) dispatchRequestFrame(frame *museServiceFrame) {
	s.reqMu.Lock()
	pending := s.requests[frame.StreamID]
	if pending != nil {
		pending.onFrame(frame)
	}
	s.reqMu.Unlock()
}

func (s *museSession) removeRequest(streamID int64) {
	s.reqMu.Lock()
	delete(s.requests, streamID)
	s.reqMu.Unlock()
}

func (s *museSession) failAllRequests(err error) {
	s.reqMu.Lock()
	for _, pending := range s.requests {
		pending.fail(err)
	}
	s.requests = make(map[int64]*musePendingRequest)
	s.reqMu.Unlock()
}

// request sends one complete device-originated request and waits for the
// buffered response (mirrors link_client._request with an inline body).
func (s *museSession) request(method, path string, body []byte, headers []museHeader, timeout time.Duration) (int32, []byte, error) {
	pending := &musePendingRequest{done: make(chan museRequestResult, 1)}
	s.sendMu.Lock()
	streamID, frames, err := s.transport.encryptHTTPRequest(method, path, body, headers)
	if err == nil {
		s.reqMu.Lock()
		s.requests[streamID] = pending
		s.reqMu.Unlock()
		err = s.sendFramesLocked(frames)
	}
	s.sendMu.Unlock()
	if err != nil {
		s.removeRequest(streamID)
		return 0, nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-pending.done:
		s.removeRequest(streamID)
		return res.status, res.body, res.err
	case <-timer.C:
		s.removeRequest(streamID)
		s.sendMu.Lock()
		if resetFrames, rerr := s.transport.encryptReset(streamID, museResetCancelled, "request ended"); rerr == nil {
			_ = s.sendFramesLocked(resetFrames)
		}
		s.sendMu.Unlock()
		return 0, nil, errors.New("muse link: request timed out")
	}
}

// museNotifySessionID is the Muse side chat that board notifications
// (motion clip ready) are delivered to: frank's "Nanodo final improve"
// chat, so alerts land in the conversation he is working in instead of
// the main chat (frank, 2026-12-13). An empty value would mean the
// main chat.
const museNotifySessionID = "a0969b94-e12d-40a7-a0b9-dfba24d2be9a"

// sendChat posts a text user message to Muse (mirrors link_client.send_chat).
func (s *museSession) sendChat(message string) error {
	chatBody := map[string]any{
		"message":         message,
		"output_modality": "text",
		"device_id":       s.st.nodeID,
	}
	if museNotifySessionID != "" {
		chatBody["session_id"] = museNotifySessionID
	}
	payload, err := json.Marshal(chatBody)
	if err != nil {
		return err
	}
	headers := []museHeader{
		{Key: "Content-Type", Value: "application/json"},
		{Key: "x-request-id", Value: museUUID4()},
		{Key: "x-app-id", Value: museAppID},
	}
	status, body, err := s.request("POST", museChatPath, payload, headers, museRequestTimeout)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		preview := string(body)
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return fmt.Errorf("chat request rejected: HTTP %d: %s", status, preview)
	}
	log.Printf("MUSELINK: user message delivered (HTTP %d)", status)
	return nil
}

var museCurrentSessionMu sync.Mutex
var museCurrentSession *museSession

func museSetCurrentSession(s *museSession) {
	museCurrentSessionMu.Lock()
	museCurrentSession = s
	museCurrentSessionMu.Unlock()
}

func museGetCurrentSession() *museSession {
	museCurrentSessionMu.Lock()
	defer museCurrentSessionMu.Unlock()
	return museCurrentSession
}

// MuseSendUserMessage posts a text message to Muse from this device over
// the device link (send-user-msg). It never blocks the caller: with no
// live session the message is dropped with a log line.
func MuseSendUserMessage(text string) {
	s := museGetCurrentSession()
	if s == nil {
		log.Printf("MUSELINK: user message dropped (link down): %.80s", text)
		return
	}
	go func() {
		if err := s.sendChat(text); err != nil {
			log.Printf("MUSELINK: send user message failed: %v", err)
		}
	}()
}

// MuseNotifyClipReady tells Muse a motion clip finished recording so it
// can fetch and analyze it right away.
func MuseNotifyClipReady(name string, size int64, reason string) {
	if reason == "manual" {
		return // manual recordings are Muse-initiated; no notification
	}
	MuseSendUserMessage(fmt.Sprintf("Motion clip ready on nanodo board #1: %s (%d bytes, reason: %s). Fetch it from /mnt/UDISK/nanodo-downloads/%s via file.read, analyze it, and tell frank what you see.", name, size, reason, name))
}

func (s *museSession) handleInvoke(msg map[string]any) {
	invokeID, _ := msg["id"].(string)
	if invokeID == "" {
		return
	}
	commandRaw, hasCommand := msg["command"]
	command, isString := commandRaw.(string)
	if hasCommand && !isString {
		_ = s.sendControl(map[string]any{"method": "link.result", "id": invokeID, "ok": false, "error": "command must be a string"})
		return
	}
	// One invoke at a time on the board (memory budget).
	s.invokeSem <- struct{}{}
	defer func() { <-s.invokeSem }()
	params, _ := msg["params"].(map[string]any)
	if params == nil {
		params = map[string]any{}
	}
	timeoutMs, _ := msg["timeout_ms"].(float64)
	started := time.Now()
	var result map[string]any
	switch command {
	case "device.health":
		result = map[string]any{"ok": true, "payload": museHealthPayload()}
	case "file.read":
		result = museFileRead(params)
	case "file.write":
		result = museFileWrite(params)
	case "system.run":
		result = museSystemRun(params, timeoutMs)
	case "oled.text":
		result = museOLEDText(params)
	case "speaker.play":
		result = museSpeakerPlay(params)
	case "motion.arm":
		result = museMotionArm()
	case "motion.disarm":
		result = museMotionDisarm()
	case "duty.set":
		result = museDutySet(params)
	case "duty.get":
		result = museDutyGet()
	case "camera.snapshot":
		result = museCameraSnapshot(params)
	case "camera.record":
		result = museCameraRecord(params)
	case "gauge.read":
		result = museGaugeRead(params)
	case "gauge.calibrate":
		result = museGaugeCalibrate(params)
	case "rtsp.set":
		result = museRTSPSet(params)
	case "rtsp.get":
		result = museRTSPGet()
	case "detector.set":
		result = museDetectorSet(params)
	case "detector.get":
		result = museDetectorGet()
	case "drive.config":
		result = museDriveConfig(params)
	case "drive.auth":
		result = museDriveAuth(params)
	case "drive.status":
		result = museDriveStatus()
	case "drive.upload":
		result = museDriveUpload(params)
	case "drive.upload_status":
		result = museDriveUploadStatus(params)
	default:
		result = map[string]any{"ok": false, "error": "unsupported command: " + command}
	}
	out := map[string]any{"method": "link.result", "id": invokeID}
	for k, v := range result {
		out[k] = v
	}
	log.Printf("MUSELINK: invoke %s ok=%v in %d ms", command, result["ok"], time.Since(started).Milliseconds())
	if err := s.sendControl(out); err != nil {
		log.Printf("MUSELINK: send link.result failed: %v", err)
	}
}

func (s *museSession) handleMessage(msg map[string]any) (museOutcome, bool) {
	if id, _ := msg["id"].(string); id == s.registerID && msg["method"] == nil {
		if msg["error"] != nil || msg["ok"] == false {
			log.Println("MUSELINK: link.register rejected")
			return museOutcomeForbidden, true
		}
		s.registeredAt = time.Now()
		log.Printf("MUSELINK: registered with Muse as %s", s.st.nodeID)
		return museOutcomeClosed, false
	}
	if event, _ := msg["event"].(string); event == "link.unpaired" || event == "node.unpaired" {
		log.Println("MUSELINK: Muse removed this device (unpaired)")
		return museOutcomeUnpaired, true
	}
	if method, _ := msg["method"].(string); method == "link.invoke" {
		go s.handleInvoke(msg)
	}
	return museOutcomeClosed, false
}

func (s *museSession) readLoop() museOutcome {
	decoder := &museMessageDecoder{}
	for {
		ctx := context.Background()
		typ, raw, err := s.ws.Read(ctx)
		if err != nil {
			log.Printf("MUSELINK: control connection closed: %v", err)
			return museOutcomeClosed
		}
		if typ != websocket.MessageBinary {
			log.Println("MUSELINK: ignoring text frame on Noise connection")
			continue
		}
		frame, err := s.transport.decryptFrame(raw)
		if err != nil {
			log.Printf("MUSELINK: decrypt failed: %v", err)
			return museOutcomeClosed
		}
		if frame == nil {
			continue
		}
		if frame.StreamID != s.streamID {
			// Device-originated request streams (e.g. /chat/stream).
			s.dispatchRequestFrame(frame)
			continue
		}
		if frame.Kind == museFrameReset {
			log.Printf("MUSELINK: control stream reset: %s", frame.Reset.Reason)
			return museOutcomeClosed
		}
		var data []byte
		var ended bool
		if frame.Kind == museFrameResponse {
			if frame.Response.Status < 200 || frame.Response.Status >= 300 {
				log.Printf("MUSELINK: /link-control refused: HTTP %d", frame.Response.Status)
				if frame.Response.Status == 403 {
					return museOutcomeForbidden
				}
				return museOutcomeClosed
			}
			data, ended = frame.Response.Body, frame.Response.EndBody
		} else {
			data, ended = frame.Chunk.Data, frame.Chunk.EndBody
		}
		messages, err := decoder.feed(data)
		if err != nil {
			log.Printf("MUSELINK: control decode failed: %v", err)
			return museOutcomeClosed
		}
		for _, msg := range messages {
			if outcome, done := s.handleMessage(msg); done {
				return outcome
			}
		}
		if ended {
			log.Println("MUSELINK: control stream ended by VM")
			return museOutcomeClosed
		}
	}
}

func (s *museSession) pingLoop(done chan struct{}) {
	ticker := time.NewTicker(musePingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), musePingInterval)
			err := s.ws.Ping(ctx)
			cancel()
			if err != nil {
				log.Printf("MUSELINK: ping failed: %v", err)
				s.ws.Close(websocket.StatusNormalClosure, "ping failed")
				return
			}
		}
	}
}

// museRunSession runs one connection round; returns outcome + registered duration.
func museRunSession(st *museLinkState, vm *museVM) (museOutcome, time.Duration) {
	host := st.pairing.NoiseHost
	if host == "" {
		host = museDefaultNoiseHost
	}
	vmID := vm.ID
	if vmID == "" {
		vmID = vm.Name
	}
	wsURL := fmt.Sprintf("wss://%s/v1/noise?vm_id=%s", host, url.QueryEscape(vmID))
	tlsCfg, err := museTLSConfig(st)
	if err != nil {
		log.Printf("MUSELINK: TLS setup failed: %v", err)
		return museOutcomeClosed, 0
	}
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	dialCtx, cancel := context.WithTimeout(context.Background(), museHandshakeTimeout)
	ws, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient:      httpClient,
		CompressionMode: websocket.CompressionDisabled,
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + vm.AuthToken},
			"User-Agent":    {museUserAgent()},
		},
	})
	cancel()
	if err != nil {
		if resp != nil && (resp.StatusCode == 401 || resp.StatusCode == 403) {
			log.Printf("MUSELINK: VM refused connection: HTTP %d", resp.StatusCode)
			if resp.StatusCode == 401 {
				return museOutcomeAuthRejected, 0
			}
			return museOutcomeForbidden, 0
		}
		log.Printf("MUSELINK: dial failed: %v", err)
		return museOutcomeClosed, 0
	}
	defer ws.Close(websocket.StatusNormalClosure, "session ended")
	ws.SetReadLimit(museWSReadLimit)

	// Noise XX handshake (device is initiator).
	initiator := newMuseNoiseInitiator()
	if err := initiator.initialize(); err != nil {
		log.Printf("MUSELINK: noise init failed: %v", err)
		return museOutcomeClosed, 0
	}
	msg1, err := initiator.writeMessage1()
	if err != nil {
		log.Printf("MUSELINK: noise msg1 failed: %v", err)
		return museOutcomeClosed, 0
	}
	hsCtx, hsCancel := context.WithTimeout(context.Background(), museHandshakeTimeout)
	defer hsCancel()
	if err := ws.Write(hsCtx, websocket.MessageBinary, msg1); err != nil {
		log.Printf("MUSELINK: noise msg1 send failed: %v", err)
		return museOutcomeClosed, 0
	}
	typ, msg2, err := ws.Read(hsCtx)
	if err != nil {
		log.Printf("MUSELINK: noise msg2 read failed: %v", err)
		return museOutcomeClosed, 0
	}
	if typ != websocket.MessageBinary {
		log.Println("MUSELINK: noise handshake got a text frame")
		return museOutcomeClosed, 0
	}
	if _, err := initiator.readMessage2(msg2); err != nil {
		log.Printf("MUSELINK: noise msg2 failed: %v", err)
		return museOutcomeClosed, 0
	}
	msg3, err := initiator.writeMessage3()
	if err != nil {
		log.Printf("MUSELINK: noise msg3 failed: %v", err)
		return museOutcomeClosed, 0
	}
	if err := ws.Write(hsCtx, websocket.MessageBinary, msg3); err != nil {
		log.Printf("MUSELINK: noise msg3 send failed: %v", err)
		return museOutcomeClosed, 0
	}
	sendCipher, recvCipher, err := initiator.split()
	if err != nil {
		log.Printf("MUSELINK: noise split failed: %v", err)
		return museOutcomeClosed, 0
	}
	log.Println("MUSELINK: Noise session established")

	session := &museSession{
		st:        st,
		vm:        vm,
		ws:        ws,
		transport: newMuseTransport(sendCipher, recvCipher),
		invokeSem: make(chan struct{}, 1),
		requests:  make(map[int64]*musePendingRequest),
	}
	streamID, frames, err := session.transport.startStreamRequest("POST", "/link-control", nil)
	if err != nil {
		log.Printf("MUSELINK: open control stream failed: %v", err)
		return museOutcomeClosed, 0
	}
	session.streamID = streamID
	session.sendMu.Lock()
	err = session.sendFramesLocked(frames)
	session.sendMu.Unlock()
	if err != nil {
		log.Printf("MUSELINK: control stream send failed: %v", err)
		return museOutcomeClosed, 0
	}
	session.registerID = museUUID4()
	register := museRegisterMessage(st, session.registerID)
	encoded, err := museEncodeControlMessage(register)
	if err != nil || len(encoded) > museMaxControlBytes {
		log.Println("MUSELINK: link.register exceeds control message budget")
		return museOutcomeClosed, 0
	}
	if err := session.sendControl(register); err != nil {
		log.Printf("MUSELINK: send link.register failed: %v", err)
		return museOutcomeClosed, 0
	}
	log.Printf("MUSELINK: sent link.register as %s", st.nodeID)

	museSetCurrentSession(session)
	done := make(chan struct{})
	go session.pingLoop(done)
	outcome := session.readLoop()
	close(done)
	museSetCurrentSession(nil)
	session.failAllRequests(errors.New("muse link: session ended"))
	var lasted time.Duration
	if !session.registeredAt.IsZero() {
		lasted = time.Since(session.registeredAt)
	}
	return outcome, lasted
}

type museBackoff struct {
	failures int
	floor    time.Duration
}

func (b *museBackoff) next() time.Duration {
	shift := b.failures
	if shift > 16 {
		shift = 16
	}
	delay := museBackoffBase << shift
	if delay > museBackoffMax || delay < 0 {
		delay = museBackoffMax
	}
	b.failures++
	if delay < b.floor {
		delay = b.floor
	}
	return delay
}

func (b *museBackoff) reset() {
	b.failures = 0
	b.floor = 0
}

// startMuseLink runs the device-link session manager forever. It is started
// once from main after the network stage; every failure path backs off and
// retries, and missing pairing state just polls slowly. Unpaired/revoked
// stops the manager (state files are left in place for re-pairing).
func startMuseLink() {
	go func() {
		backoff := &museBackoff{}
		var lastRefreshAttempt time.Time
		tokenRejected := false
		for {
			st, err := museLoadState()
			if err != nil {
				log.Printf("MUSELINK: not paired (%v); waiting for pairing state in %s", err, museStateDir())
				time.Sleep(museUnpairedPoll)
				continue
			}
			client, err := museHTTPClient(st)
			if err != nil {
				log.Printf("MUSELINK: HTTP client setup failed: %v", err)
				time.Sleep(museUnpairedPoll)
				continue
			}
			ctx := context.Background()
			// Rotate the device token at 3 h age (throttled to 1 attempt / 300 s).
			savedAt := time.Unix(int64(st.pairing.AccessTokenSavedAt), 0)
			if time.Since(savedAt) > museTokenRefreshAge && time.Since(lastRefreshAttempt) >= museTokenRetryInterval {
				lastRefreshAttempt = time.Now()
				status, rerr := museRefreshToken(ctx, client, st)
				if rerr != nil {
					if status == 401 {
						log.Println("MUSELINK: pairing revoked (refresh 401); stopping device link, re-pair to resume")
						return
					}
					log.Printf("MUSELINK: token refresh failed (transient): %v", rerr)
				}
			}
			vms, status, ferr := museFetchVMs(ctx, client, st)
			if status == 401 {
				log.Println("MUSELINK: device token rejected by API; refreshing")
				lastRefreshAttempt = time.Now()
				rstatus, rerr := museRefreshToken(ctx, client, st)
				if rerr != nil {
					if rstatus == 401 {
						log.Println("MUSELINK: pairing revoked (refresh 401); stopping device link, re-pair to resume")
						return
					}
					log.Printf("MUSELINK: forced token refresh failed: %v", rerr)
					time.Sleep(museTokenRetryInterval)
					continue
				}
				if tokenRejected {
					backoff.floor = museAuthBackoffFloor
					time.Sleep(backoff.next())
				}
				tokenRejected = true
				continue
			}
			tokenRejected = false
			if ferr != nil {
				log.Printf("MUSELINK: %v", ferr)
				time.Sleep(backoff.next())
				continue
			}
			vm := musePickVM(vms)
			if vm == nil {
				log.Println("MUSELINK: no VM available")
				time.Sleep(backoff.next())
				continue
			}
			log.Printf("MUSELINK: connecting to VM %s", vm.Name)
			outcome, lasted := museRunSession(st, vm)
			log.Printf("MUSELINK: session ended: %s (registered %.0fs)", outcome, lasted.Seconds())
			if outcome == museOutcomeUnpaired {
				log.Println("MUSELINK: device unpaired by Muse; stopping device link, re-pair to resume")
				return
			}
			healthy := lasted >= museHealthySession
			if healthy {
				backoff.reset()
			}
			if outcome == museOutcomeAuthRejected || outcome == museOutcomeForbidden {
				backoff.floor = museAuthBackoffFloor
			}
			delay := backoff.next()
			if healthy && outcome == museOutcomeClosed {
				delay = museHealthyReconnect
			}
			log.Printf("MUSELINK: reconnecting in %.0fs", delay.Seconds())
			time.Sleep(delay)
		}
	}()
}

// --- Built-in commands (mirror musegadget executor.py / fileops.py) ---

const museMaxChunkBytes = 64 * 1024
const museMaxOutputBytes = 96 * 1024

func museErr(msg string) map[string]any { return map[string]any{"ok": false, "error": msg} }
func museOK(payload map[string]any) map[string]any {
	return map[string]any{"ok": true, "payload": payload}
}

func museParamString(params map[string]any, key string) string {
	v, _ := params[key].(string)
	return v
}

func museParamInt(params map[string]any, key string, def int64) int64 {
	if v, ok := params[key].(float64); ok {
		return int64(v)
	}
	return def
}

func museParamBool(params map[string]any, key string, def bool) bool {
	if v, ok := params[key].(bool); ok {
		return v
	}
	return def
}

func museRequireAbsolute(path string) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", errors.New("path must be absolute")
	}
	return filepath.Clean(path), nil
}

// museFileRead mirrors fileops.read: up to 64 KiB, base64, next_offset/eof.
func museFileRead(params map[string]any) map[string]any {
	path, err := museRequireAbsolute(museParamString(params, "path"))
	if err != nil {
		return museErr(err.Error())
	}
	offset := museParamInt(params, "offset", 0)
	limit := museParamInt(params, "limit", museMaxChunkBytes)
	if limit > museMaxChunkBytes {
		limit = museMaxChunkBytes
	}
	if offset < 0 || limit <= 0 {
		return museErr("offset must be >= 0 and limit > 0")
	}
	f, err := os.Open(path)
	if err != nil {
		return museErr(err.Error())
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return museErr(err.Error())
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return museErr(err.Error())
	}
	buf := make([]byte, limit+1)
	n, _ := io.ReadFull(f, buf)
	data := buf[:n]
	eof := int64(len(data)) <= limit
	if int64(len(data)) > limit {
		data = data[:limit]
	}
	return museOK(map[string]any{
		"path":        path,
		"size":        info.Size(),
		"offset":      offset,
		"next_offset": offset + int64(len(data)),
		"eof":         eof,
		"data_b64":    base64.StdEncoding.EncodeToString(data),
	})
}

func musePartialPath(path string) string {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	return filepath.Join(dir, "."+base+".muse-partial")
}

// museFileWrite mirrors fileops.write: sequential 64 KiB chunks into a
// private partial file, atomic rename on final (sha256 checked if given).
func museFileWrite(params map[string]any) map[string]any {
	path, err := museRequireAbsolute(museParamString(params, "path"))
	if err != nil {
		return museErr(err.Error())
	}
	offset := museParamInt(params, "offset", 0)
	data, err := base64.StdEncoding.DecodeString(museParamString(params, "data_b64"))
	if err != nil {
		return museErr("invalid data_b64")
	}
	if len(data) > museMaxChunkBytes {
		return museErr(fmt.Sprintf("chunk larger than %d bytes", museMaxChunkBytes))
	}
	partial := musePartialPath(path)
	var f *os.File
	if offset == 0 {
		if museParamBool(params, "create_parents", false) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return museErr(err.Error())
			}
		}
		f, err = os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	} else {
		f, err = os.OpenFile(partial, os.O_WRONLY, 0o600)
		if err != nil {
			return museErr("no write in progress; start at offset 0")
		}
	}
	if err != nil {
		return museErr(err.Error())
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		f.Close()
		return museErr(err.Error())
	}
	if offset != size {
		f.Close()
		return museErr(fmt.Sprintf("expected offset %d, got %d", size, offset))
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return museErr(err.Error())
	}
	written := offset + int64(len(data))
	if err := f.Close(); err != nil {
		return museErr(err.Error())
	}
	if !museParamBool(params, "final", false) {
		return museOK(map[string]any{"path": path, "received": written, "complete": false})
	}
	pf, err := os.Open(partial)
	if err != nil {
		return museErr(err.Error())
	}
	h := sha256.New()
	_, copyErr := io.Copy(h, pf)
	pf.Close()
	if copyErr != nil {
		return museErr(copyErr.Error())
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if expected := museParamString(params, "sha256"); expected != "" && !strings.EqualFold(expected, digest) {
		_ = os.Remove(partial)
		return museErr("sha256 mismatch; write discarded")
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	_ = os.Chmod(partial, mode)
	if museParamBool(params, "overwrite", true) {
		if err := os.Rename(partial, path); err != nil {
			return museErr(err.Error())
		}
	} else {
		if err := os.Link(partial, path); err != nil {
			return museErr(err.Error())
		}
		_ = os.Remove(partial)
	}
	return museOK(map[string]any{"path": path, "received": written, "complete": true, "sha256": digest})
}

// museClipOutput mirrors executor._clip: lossy UTF-8, cap per stream.
func museClipOutput(data []byte) (string, bool) {
	cut := len(data) > museMaxOutputBytes
	if cut {
		data = data[:museMaxOutputBytes]
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), cut
}

type museCappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *museCappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	if room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

// museSystemRun mirrors executor.system_run via /bin/sh (Tina ash).
func museSystemRun(params map[string]any, invokeTimeoutMs float64) map[string]any {
	command := museParamString(params, "command")
	if strings.TrimSpace(command) == "" {
		return museErr("command is required")
	}
	requested := museParamInt(params, "timeout_ms", int64(invokeTimeoutMs))
	timeoutS := 120.0
	if requested > 0 {
		timeoutS = float64(requested) / 1000
		if timeoutS > 600 {
			timeoutS = 600
		}
	}
	cwd := museParamString(params, "cwd")
	if cwd == "" {
		cwd = "/root"
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutS*float64(time.Second)))
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = cwd
	cmd.Env = []string{"HOME=/root", "USER=root", "LOGNAME=root", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
	stdout := &museCappedBuffer{limit: museMaxOutputBytes + 1}
	stderr := &museCappedBuffer{limit: museMaxOutputBytes + 1}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	started := time.Now()
	runErr := cmd.Run()
	timedOut := ctx.Err() == context.DeadlineExceeded
	exitCode := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else if !timedOut {
			return museErr(fmt.Sprintf("could not start command: %v", runErr))
		} else {
			exitCode = -1
		}
	}
	out, outCut := museClipOutput(stdout.buf.Bytes())
	errText, errCut := museClipOutput(stderr.buf.Bytes())
	_ = utf8.RuneCountInString // keep utf8 import anchored if unused elsewhere
	return museOK(map[string]any{
		"stdout":      out,
		"stderr":      errText,
		"exit_code":   exitCode,
		"timed_out":   timedOut,
		"truncated":   outCut || errCut,
		"duration_ms": time.Since(started).Milliseconds(),
	})
}

// museOLEDText shows text on the board OLED using the same message-row
// mechanism as the web Interactive Type-to-OLED path (customer_message.go),
// held a little longer so it is easy to see.
func museOLEDText(params map[string]any) map[string]any {
	const hold = 10 * time.Second
	text := strings.TrimSpace(museParamString(params, "text"))
	if text == "" || len(text) > 64 || strings.IndexFunc(text, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
		return museErr("text must be 1-64 printable ASCII characters")
	}
	var rows [4]string
	for i := 0; text != "" && i < len(rows); i++ {
		width := len(text)
		if width > 16 {
			width = 16
		}
		rows[i], text = text[:width], text[width:]
	}
	oledDisplayMu.Lock()
	if oled == nil {
		oledDisplayMu.Unlock()
		return museErr("display unavailable")
	}
	oledMessageRows = rows
	oledMessageUntil = time.Now().Add(hold)
	if oledMessageTimer != nil {
		oledMessageTimer.Stop()
	}
	oledMessageTimer = time.AfterFunc(hold, showOLEDConnections)
	writeOLEDRowsLocked(rows)
	oledDisplayMu.Unlock()
	shown := strings.TrimSpace(strings.Join(rows[:], " "))
	log.Printf("MUSELINK: oled.text %q", shown)
	return museOK(map[string]any{"shown": shown, "hold_s": int(hold / time.Second)})
}

// museSpeakerPlay plays a board-side WAV file on the speaker through the
// existing customer-WAV playback path (tinyplay shim to the nanoaudio
// daemon). Format: PCM 16-bit mono 16000 Hz, up to 12 s (validCustomerWAV).
// Muse synthesises speech on its side; the board only plays audio.
func museSpeakerPlay(params map[string]any) map[string]any {
	path, err := museRequireAbsolute(museParamString(params, "path"))
	if err != nil {
		return museErr(err.Error())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return museErr("read wav failed: " + err.Error())
	}
	if !validCustomerWAV(data) {
		return museErr("wav must be PCM 16-bit mono 16000 Hz, max 12 s")
	}
	if !customerPlaying.CompareAndSwap(false, true) {
		return museErr("audio busy")
	}
	defer customerPlaying.Store(false)
	if err := playCustomerWAV(data); err != nil {
		return museErr("playback failed: " + err.Error())
	}
	log.Printf("MUSELINK: speaker.play %s (%d bytes)", path, len(data))
	return museOK(map[string]any{"played": path, "bytes": len(data)})
}

// museMotionArm arms the on-board motion detector through the same
// applyMotionCommand path as the left button and MQTT set_motion.
func museMotionArm() map[string]any {
	applyMotionCommand(true, 0)
	armed := motionArmed.Load()
	log.Printf("MUSELINK: motion.arm -> armed=%v", armed)
	return museOK(map[string]any{"armed": armed})
}

// museMotionDisarm disarms the on-board motion detector through the same
// applyMotionCommand path as the left button and MQTT set_motion.
func museMotionDisarm() map[string]any {
	applyMotionCommand(false, 0)
	armed := motionArmed.Load()
	log.Printf("MUSELINK: motion.disarm -> armed=%v", armed)
	return museOK(map[string]any{"armed": armed})
}
