package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	// neturl "net/url"
	"os"
	"os/exec"
	ossignal "os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aler9/gortsplib/v2"
	"github.com/aler9/gortsplib/v2/pkg/format"
	"github.com/aler9/gortsplib/v2/pkg/formatdecenc/rtph264"
	"github.com/aler9/gortsplib/v2/pkg/url"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v3"
	"github.com/pion/webrtc/v3/pkg/media"
	"go.bug.st/serial"
	"gopkg.in/yaml.v3"
	"periph.io/x/conn/v3/gpio"
	"periph.io/x/conn/v3/gpio/gpioreg"
	"periph.io/x/conn/v3/i2c"
	"periph.io/x/conn/v3/i2c/i2creg"
	"periph.io/x/host/v3"

	"nd-v26bx/boundedlog"
	"nd-v26bx/pwmsysfs"
	"nd-v26bx/signal"
)

const (
	ConfigPath = "/usr/local/bin/conf.yaml"
	IMEIPath   = "/etc/modem_imei"
	CHIPPath   = "/etc/chipid"
	// 蓝灯 GPIO 224 由 signal 包统一驱动（signal/led.go），这里不再重复定义。
	extGPIO1Pin        = "139"
	extGPIO2Pin        = "11"
	extGPIO3Pin        = "64"
	servo1InitialAngle = 90.0 // 舵机1初始角度
	escInitialValue    = 0.0  // ESC初始值
	servo2InitialAngle = 90.0 // 舵机2初始角度
	servo3InitialAngle = 90.0 // 舵机3初始角度
	servo4InitialAngle = 90.0 // 舵机4初始角度
	servo5InitialAngle = 90.0 // 舵机5初始角度
)

type conf struct {
	SN       string `yaml:"sn"`
	Com      string `yaml:"dev"`
	BaudRate int    `yaml:"baudrate"`
	VidSrc   string `yaml:"vidSrc"`
	SURL     string `yaml:"rtcssURL"`
	SignalingKey string `yaml:"signalingKey"`
	RtspURL  string `yaml:"rtspURL"`
}

type module struct {
	ConnStat  string `json:"connStat"`
	NetAct    string `json:"network"`
	Mccmnc    string `json:"mccmnc"`
	PcellID   string `json:"pcellID"`
	Freqband  string `json:"freqband"`
	Rsrp      string `json:"rsrp"`
	Rsrq      string `json:"rsrq"`
	Sinr      string `json:"sinr"`
	Latitude  string `json:"latitude"`
	Longitude string `json:"longitude"`
	Altitude  string `json:"altitude"`
	UTC       string `json:"UTC"`
	IMEI      string `json:"IMEI"`
}

var byte_to_gpiopin = map[byte]string{
	0x01: extGPIO1Pin,
	0x02: extGPIO2Pin,
	0x03: extGPIO3Pin,
}
var disconn_mode int = 0
var verbose *bool
var hasmodule bool
var cf conf
var byte_to_pwm = map[byte]*pwmsysfs.AWPWMPin{}

// 定义全局变量，这样所有函数都能访问它
var udpConn *net.UDPConn

var i2cBus i2c.BusCloser
var oled *OLED128x32

// appModeLabel is the mode name shown on the OLED second row.
// The four product builds (nd-v26bx-a/b/c/d) differ only by this label.
var appModeLabel = "MUSE"
var currentVideoTrack *webrtc.TrackLocalStaticSample
var videoStreamMu sync.Mutex
var videoStreamStop chan struct{}
var videoStreamSource string

// videoTransportActive is true while a WebRTC video stream is being delivered.
// Video transport and motion detection must never run together: both read the
// single rtsp://127.0.0.1/live publisher on a 54 MB box, and the second
// consumer starves the encoder until the capture process dies and the picture
// freezes after about two minutes.
var videoTransportActive atomic.Bool
var webRTCDataActivity atomic.Bool

// internetUp 记录"外网是否真的可达"，由后台 30 秒一次的探测更新。
// 它和信令在线是两层：外网通只是前提，信令还可能没连上。蓝灯靠这两层决定三档。
var internetUp atomic.Bool
var rtspMu sync.Mutex
var rtspStreaming bool

// MIPI camera is initialized at boot and stays alive (idle) for the whole
// run: no FFmpeg, no motion analysis until a session takes it. The video
// session and motion detection are mutually exclusive and switch the camera
// between the video and detection profiles through switchMotionCamera.
var mipiMu sync.Mutex
var mipiRunning bool

var disconnectHandled bool
var reconnecting bool
var reconnectMu sync.Mutex

// nanodo box 增加两个按键 20260806
var leftButton gpio.PinIn
var rightButton gpio.PinIn

// === ZR10 PTZ 相机 UDP 目标地址 ===
const (
	// 如果你现在 ZR10 设置的是 192.168.0.25，就用这个；
	// 如果你后面又改回 192.168.144.25，请把这里同步改掉。
	ptzIP   = "192.168.0.25"
	ptzPort = 37260
)

// 修改后的 SendUDP，增加 []byte 返回值
func SendUDP(payload []byte, ip string, port int) ([]byte, error) {
	addr := &net.UDPAddr{
		IP:   net.ParseIP(ip),
		Port: port,
	}
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	_, err = conn.Write(payload)
	if err != nil {
		return nil, err
	}

	// ⭐ 关键：设置读取超时，等待云台回包
	conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	buf := make([]byte, 512)

	n, _, err := conn.ReadFromUDP(buf)
	if err == nil && n > 0 {
		log.Printf("UDP 获取到回包数据: % X", buf[:n]) // 👈 加入这行，观察控制台
		return buf[:n], nil
	}
	return nil, err
}

type rtspCamera struct {
	IP  string `json:"ip"`
	URL string `json:"url"`
}

type rtspListResponse struct {
	Type    string       `json:"type"`
	Cmd     string       `json:"cmd"`
	Count   int          `json:"count"`
	Cameras []rtspCamera `json:"cameras"`
}

// Serialize OLED writes from connection callbacks and the periodic refresh.
var oledDisplayMu sync.Mutex
var oledRows [4]string
var oledRowsValid bool
var oledDataUntil time.Time

// oledIDHoldUntil：开机 chipid 整屏页的保持窗口，期间不让连接状态页覆盖它。
var oledIDHoldUntil time.Time

var wlanSignalLevel atomic.Int32

func oledText(s string) string {
	// The 128-pixel row holds 16 ASCII glyphs at x=0 (8 pixels each).
	var out []byte
	for _, ch := range s {
		if ch < 32 || ch > 126 {
			ch = '?'
		}
		out = append(out, byte(ch))
		if len(out) == 16 {
			break
		}
	}
	return string(out)
}

func showOLEDConnections() {
	oledDisplayMu.Lock()
	defer oledDisplayMu.Unlock()
	if oled == nil {
		return
	}
	now := time.Now()
	if now.Before(oledIDHoldUntil) {
		return
	}
	if now.Before(oledMessageUntil) {
		writeOLEDRowsLocked(oledMessageRows)
		return
	}
	if !oledMessageUntil.IsZero() {
		oledMessageRows = [4]string{}
		oledMessageUntil = time.Time{}
		if oledMessageTimer != nil {
			oledMessageTimer.Stop()
			oledMessageTimer = nil
		}
	}

	iface, ip := getSSHLocalIP()
	label := "OFFLINE"
	if iface == "eth0" {
		label = "LAN"
	} else if iface == "wlan0" {
		label = "WLAN"
		if level := wlanSignalLevel.Load(); level != 0 {
			label = fmt.Sprintf("WLAN LV%d", level)
		}
	}
	network := label
	if ip != "" {
		network += " " + ip
	}
	// A full IPv4 plus WLAN can exceed 16 glyphs. Rotate the first row between
	// interface and complete IP in that case; never truncate an address.
	if len(network) > 16 {
		if now.Unix()/2%2 == 0 {
			network = label
		} else {
			network = ip
		}
	}
	signaling, mqttStatus, rtcStatus := "", "", ""
	modeRow := appModeLabel
	if mqttSignalOnline.Load() {
		signaling = "SIGNALING"
	}
	if signaling != "" {
		modeRow = appModeLabel + " " + signaling
	}
	if channel := mqttActive.Load(); channel != nil && channel.Connected() {
		mqttStatus = "MQTT"
	}
	if mqttAppConnected.Load() {
		rtcStatus = "WEBRTC"
		if webRTCDataActivity.Swap(false) {
			oledDataUntil = now.Add(4 * time.Second)
		}
		videoStreamMu.Lock()
		source := videoStreamSource
		videoStreamMu.Unlock()
		if source != "" {
			rtcStatus += " " + source
		}
		if now.Before(oledDataUntil) {
			rtcStatus += " DATA"
		}
	} else {
		oledDataUntil = time.Time{}
	}
	// Fourth row: show ARM while motion detection is armed, so the board
	// itself says whether the Arm command took effect. ON DUTY shares
	// ARM's level and its row: disarmed but on duty, the row shows DUTY
	// so the board itself says it has a job and video must wait.
	// Otherwise the row keeps its usual WEBRTC status or stays empty.
	if motionArmed.Load() {
		rtcStatus = "ARM"
	} else if dutyOn() {
		rtcStatus = "DUTY"
	}
	writeOLEDRowsLocked([4]string{network, modeRow, mqttStatus, rtcStatus})
}

func writeOLEDRowsLocked(rows [4]string) {
	for row, text := range rows {
		if !oledRowsValid || text != oledRows[row] {
			oled.ShowString(row, 0, fmt.Sprintf("%-16s", oledText(text)))
		}
	}
	oledRows, oledRowsValid = rows, true
}

// Existing status callbacks request a refresh of the connection screen.
func showOLEDLines(_, _, _, _ string) {
	showOLEDConnections()
}

func startOLEDConnectionRefresh() {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		refreshWLANSignal()
		for range ticker.C {
			refreshWLANSignal()
		}
	}()
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			showOLEDConnections()
		}
	}()
}

func refreshWLANSignal() {
	if iface, _ := getSSHLocalIP(); iface != "wlan0" {
		wlanSignalLevel.Store(0)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "/usr/sbin/iw", "dev", "wlan0", "link").Output()
	if err == nil {
		for _, line := range strings.Split(string(output), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "signal:" && fields[2] == "dBm" {
				signal, err := strconv.Atoi(fields[1])
				if err == nil && signal >= -127 && signal < 0 {
					// Each 5 dB step from -90 to -45 maps to a level from 1 to 10.
					level := max(1, min(10, 1+(signal+90)/5))
					wlanSignalLevel.Store(int32(level))
					return
				}
			}
		}
	}
	wlanSignalLevel.Store(0)
}

func showOLEDStatus(step, status string) {
	showOLEDLines("NANODO", step, status, "")
}

func getPublicIPOnce() (string, error) {
	client := http.Client{Timeout: 3 * time.Second}
	urls := []string{
		"http://api.ipify.org",
		"http://ifconfig.me/ip",
	}
	for _, u := range urls {
		resp, err := client.Get(u)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		ip := strings.TrimSpace(string(body))
		if net.ParseIP(ip) != nil {
			return ip, nil
		}
	}
	return "", fmt.Errorf("failed to get public ip")
}

func waitPublicIP() string {
	for i := 0; i < 10; i++ {
		ip, err := getPublicIPOnce()
		if err == nil && ip != "" {
			return ip
		}
		log.Printf("NET: waiting public ip, retry=%d err=%v", i+1, err)
		showOLEDLines("NANODO", "GET PUBLIC IP", fmt.Sprintf("TRY %d", i+1), "")
		time.Sleep(2 * time.Second)
	}
	return "UNKNOWN"
}

// defaultRouteIface returns the interface carrying the default route
// (destination 00000000 in /proc/net/route) with the lowest metric,
// or "" when there is no default route.
func defaultRouteIface() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	best := ""
	bestMetric := 0
	for i, line := range strings.Split(string(data), "\n") {
		if i == 0 || line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" {
			continue
		}
		m, err := strconv.Atoi(f[6])
		if err != nil {
			continue
		}
		if best == "" || m < bestMetric {
			best, bestMetric = f[0], m
		}
	}
	return best
}

// ipv4OfIface returns the first usable IPv4 address of the named
// interface, skipping loopback and link-local addresses.
func ipv4OfIface(name string) (string, bool) {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return "", false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", false
	}
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipnet.IP.To4()
		if ip == nil || ip[0] == 127 || ip[0] == 169 {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// getSSHLocalIP returns the IPv4 address used for local SSH access.
// It follows the interface carrying the default route, so a stale eth0
// address left behind after the cable is unplugged no longer wins over
// the live wlan0 address. Without a default route it falls back to the
// previous eth0-then-wlan0 preference.
func getSSHLocalIP() (string, string) {
	if name := defaultRouteIface(); name != "" {
		if ip, ok := ipv4OfIface(name); ok {
			return name, ip
		}
	}
	for _, name := range []string{"eth0", "wlan0"} {
		if ip, ok := ipv4OfIface(name); ok {
			return name, ip
		}
	}
	return "", ""
}

func getLocalSubnet() string {
	if name := defaultRouteIface(); name != "" {
		if ip, ok := ipv4OfIface(name); ok {
			parts := strings.Split(ip, ".")
			if len(parts) == 4 {
				return strings.Join(parts[:3], ".")
			}
		}
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipnet.IP.To4()
			if ip == nil || ip[0] == 127 || ip[0] == 169 {
				continue
			}
			return fmt.Sprintf("%d.%d.%d", ip[0], ip[1], ip[2])
		}
	}
	return ""
}

func scanRTSPCameras() []rtspCamera {
	subnet := getLocalSubnet()
	if subnet == "" {
		log.Println("RTSP_SCAN: failed to get local subnet")
		showOLEDLines("RTSP SCAN", "NO SUBNET", "FAILED", "")
		return nil
	}

	log.Printf("RTSP_SCAN: scanning subnet %s.0/24", subnet)
	showOLEDLines("RTSP SCAN", subnet+".0/24", "SCANNING...", "FOUND 0")

	var wg sync.WaitGroup
	result := make(chan rtspCamera, 256)

	for i := 1; i <= 254; i++ {
		ip := fmt.Sprintf("%s.%d", subnet, i)
		wg.Add(1)
		go func(ip string) {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", ip+":554", 300*time.Millisecond)
			if err != nil {
				return
			}
			conn.Close()
			result <- rtspCamera{IP: ip, URL: fmt.Sprintf("rtsp://%s:554/ch01.264", ip)}
		}(ip)
	}

	go func() {
		wg.Wait()
		close(result)
	}()

	var cameras []rtspCamera
	for cam := range result {
		log.Printf("RTSP_SCAN: found %s", cam.URL)
		cameras = append(cameras, cam)
		showOLEDLines("RTSP FOUND", cam.IP, fmt.Sprintf("COUNT %d", len(cameras)), "")
	}

	sort.Slice(cameras, func(i, j int) bool {
		return cameras[i].IP < cameras[j].IP
	})

	showOLEDLines("RTSP SCAN DONE", fmt.Sprintf("FOUND %d", len(cameras)), "SEND TO PC", "")
	return cameras
}

func sendRTSPListToPC(dc *webrtc.DataChannel, cameras []rtspCamera) {
	showOLEDLines("SEND RTSP LIST", fmt.Sprintf("COUNT %d", len(cameras)), "TO PC", "")
	if dc == nil {
		log.Println("RTSP_SCAN: data channel is nil, cannot send rtsp list")
		showOLEDLines("SEND FAILED", "NO DATA CH", "", "")
		return
	}
	resp := rtspListResponse{
		Type:    "rtsp_list",
		Cmd:     "rtsp_list",
		Count:   len(cameras),
		Cameras: cameras,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		log.Println("RTSP_SCAN: marshal rtsp list failed:", err)
		return
	}
	if err := sendWebRTCData(dc, data); err != nil {
		log.Println("RTSP_SCAN: send rtsp list failed:", err)
		showOLEDLines("SEND FAILED", "RTSP LIST", err.Error(), "")
		return
	}
	log.Printf("RTSP_SCAN: sent %d cameras to pc", len(cameras))
	showOLEDLines("RTSP LIST SENT", fmt.Sprintf("COUNT %d", len(cameras)), "WAIT CMD", "")
}

func sendWebRTCData(dc *webrtc.DataChannel, data []byte) error {
	if err := dc.Send(data); err != nil {
		return err
	}
	if len(data) > 0 {
		webRTCDataActivity.Store(true)
	}
	return nil
}

func sendJSONToPC(dc *webrtc.DataChannel, obj interface{}) {
	if dc == nil {
		return
	}
	data, err := json.Marshal(obj)
	if err != nil {
		log.Println("JSON: marshal failed:", err)
		return
	}
	if err := sendWebRTCData(dc, data); err != nil {
		log.Println("JSON: send failed:", err)
	}
}

func startRTSPVideoToWebRTC(rtspURL, source string, videoTrack *webrtc.TrackLocalStaticSample, dc *webrtc.DataChannel) {
	if localComputeBlocked("startRTSPVideoToWebRTC") {
		showOLEDLines("VIDEO START", "TASK BUSY", "FAILED", "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "task_busy"})
		return
	}
	if dutyBlocked("startRTSPVideoToWebRTC") {
		showOLEDLines("VIDEO START", "ON DUTY", "FAILED", "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "on_duty"})
		return
	}
	if rtspURL == "" {
		log.Println("VIDEO: empty rtsp url")
		showOLEDLines("VIDEO START", "EMPTY URL", "FAILED", "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "empty_url"})
		return
	}
	if videoTrack == nil {
		log.Println("VIDEO: videoTrack is nil, cannot start RTSP")
		showOLEDLines("VIDEO START", "NO TRACK", "FAILED", "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "no_video_track"})
		return
	}

	videoStreamMu.Lock()
	if videoStreamStop != nil {
		videoStreamMu.Unlock()
		log.Println("VIDEO: stream already running, ignore new start command")
		showOLEDLines("VIDEO", "ALREADY RUN", "WAIT", "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "already_running", "url": rtspURL})
		return
	}
	stop := make(chan struct{})
	videoStreamStop = stop
	videoStreamMu.Unlock()

	go func() {
		defer func() {
			videoTransportActive.Store(false)
			videoStreamMu.Lock()
			if videoStreamStop == stop {
				videoStreamStop = nil
				videoStreamSource = ""
			}
			videoStreamMu.Unlock()
			if r := recover(); r != nil {
				log.Printf("VIDEO: recovered from panic: %v", r)
				showOLEDLines("VIDEO", "PANIC", fmt.Sprintf("%v", r), "")
				sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": fmt.Sprintf("%v", r), "url": rtspURL})
			}
		}()

		showOLEDLines("VIDEO START", "RTSP", rtspURL, "")
		log.Println("VIDEO: Connecting to RTSP server at " + rtspURL)
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "connecting", "url": rtspURL})

		// 和以前能正常出图的版本保持一致：强制使用 TCP 方式连接 RTSP。
		tr := gortsplib.TransportTCP
		c := gortsplib.Client{
			Transport: &tr,
			// The library tears the session down after ReadTimeout without a
			// frame. This box runs under a 20 MiB memory budget, so a long GC
			// pause on the local endpoint can starve the reader for more than
			// the 10 s default and kill a perfectly healthy stream.
			ReadTimeout: 30 * time.Second,
		}

		// parse URL
		u, err := url.Parse(rtspURL)
		if err != nil {
			log.Println("VIDEO: parse RTSP URL failed:", err)
			showOLEDLines("VIDEO", "BAD RTSP URL", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "bad_url", "url": rtspURL})
			return
		}

		// connect to the server
		err = c.Start(u.Scheme, u.Host)
		if err != nil {
			log.Println("VIDEO: RTSP start failed:", err)
			showOLEDLines("VIDEO", "RTSP START", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": err.Error(), "url": rtspURL})
			return
		}
		defer c.Close()
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			select {
			case <-stop:
				_ = c.Close()
			case <-finished:
			}
		}()

		// find published medias
		medias, baseURL, _, err := c.Describe(u)
		if err != nil {
			log.Println("VIDEO: RTSP describe failed:", err)
			showOLEDLines("VIDEO", "DESCRIBE", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": err.Error(), "url": rtspURL})
			return
		}

		// find the H264 media and format
		var forma *format.H264
		medi := medias.FindFormat(&forma)
		if medi == nil {
			log.Println("VIDEO: H264 media not found")
			showOLEDLines("VIDEO", "NO H264", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "h264_not_found", "url": rtspURL})
			return
		}

		// setup RTP/H264 -> H264 decoder，完全沿用以前成功版本的逻辑。
		rtpDec := forma.CreateDecoder()

		// setup a single media
		_, err = c.Setup(medi, baseURL, 0, 0)
		if err != nil {
			log.Println("VIDEO: RTSP setup failed:", err)
			showOLEDLines("VIDEO", "SETUP", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": err.Error(), "url": rtspURL})
			return
		}

		annexbNALUStartCode := []byte{0x00, 0x00, 0x00, 0x01}
		var previousTime time.Duration
		var lastVideoError time.Time

		logVideoError := func(err error) {
			if now := time.Now(); now.Sub(lastVideoError) >= 5*time.Second {
				lastVideoError = now
				log.Printf("VIDEO ERR: %v", err)
			}
		}

		// The RTP callback below runs on gortsplib's single reader goroutine.
		// Writing a sample straight into the WebRTC track from there blocks as
		// soon as the pacer or the browser is slow to consume; the reader then
		// stops draining the RTSP socket and the local capture process blocks on
		// send, ends up in D state and dies about two minutes later.
		// Frames are queued and written from their own goroutine instead, so a
		// full queue drops frames rather than stalling the RTSP reader.
		type videoFrame struct {
			data []byte
			dur  time.Duration
		}
		frameQueue := make(chan videoFrame, 32)
		go func() {
			for {
				select {
				case <-stop:
					return
				case f := <-frameQueue:
					if err := videoTrack.WriteSample(media.Sample{Data: f.data, Duration: f.dur}); err != nil {
						logVideoError(err)
					}
				}
			}
		}()

		// called when a RTP packet arrives
		c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
			// extract NALUs from RTP packets
			// DecodeUntilMarker is necessary for the DTS extractor to work
			nalus, pts, err := rtpDec.DecodeUntilMarker(pkt)
			if err != nil {
				if err != rtph264.ErrNonStartingPacketAndNoPrevious && err != rtph264.ErrMorePacketsNeeded {
					logVideoError(err)
				}
				return
			}

			for _, nalu := range nalus {
				if len(nalu) == 0 {
					continue
				}

				naluType := nalu[0] & 0x1f
				if naluType == 5 {
					nalu = append(annexbNALUStartCode, []uint8(nalu)...)
					nalu = append(forma.SafePPS(), []uint8(nalu)...)
					nalu = append(annexbNALUStartCode, []uint8(nalu)...)
					nalu = append(forma.SafeSPS(), []uint8(nalu)...)
					nalu = append(annexbNALUStartCode, []uint8(nalu)...)
				}

				bufferDuration := pts - previousTime
				previousTime = pts
				// 这里严格使用以前成功版本的 WriteSample 方式。
				select {
				case frameQueue <- videoFrame{data: append([]byte(nil), nalu...), dur: bufferDuration}:
				default:
					// WebRTC side is behind: never block the RTSP reader.
				}
			}
		})

		// start playing
		_, err = c.Play(nil)
		if err != nil {
			log.Println("VIDEO: RTSP play failed:", err)
			showOLEDLines("VIDEO", "PLAY", "FAILED", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": err.Error(), "url": rtspURL})
			return
		}

		videoStreamMu.Lock()
		if videoStreamStop != stop {
			videoStreamMu.Unlock()
			return
		}
		videoStreamSource = source
		videoStreamMu.Unlock()
		// From here on the picture is being delivered: motion detection has to
		// leave the local RTSP publisher alone.
		videoTransportActive.Store(true)
		_ = stopDetectionCamera()
		log.Println("VIDEO: RTSP streaming started")
		showOLEDLines("VIDEO", "STREAMING", rtspURL, "")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "streaming", "url": rtspURL})

		_ = c.Wait()
		videoTransportActive.Store(false)

		// The MIPI capture side can drop its output pipe after long runs, which
		// ends this RTSP session and leaves the WebRTC track frozen. When the
		// stream was not stopped on purpose, restart the capture process and
		// reconnect instead of sitting on the last frame forever.
		videoStreamMu.Lock()
		stillActive := videoStreamStop == stop
		videoStreamMu.Unlock()
		if stillActive {
			log.Println("VIDEO: RTSP stream ended unexpectedly, restarting")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "restarting", "url": rtspURL})
			go func() {
				// The local endpoint needs a moment before it accepts a new
				// session, and a stale capture process can keep the camera busy.
				for attempt := 1; attempt <= 4; attempt++ {
					time.Sleep(3 * time.Second)
					if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
						return
					}
					if attempt > 1 {
						_ = exec.Command("/bin/sh", "-c", "kill $(pidof tinyvisionIpcV1) 2>/dev/null").Run()
						time.Sleep(1 * time.Second)
					}
					log.Printf("VIDEO: recovery attempt %d", attempt)
					startMIPICamera(dc)
					time.Sleep(4 * time.Second)
					videoStreamMu.Lock()
					recovered := videoStreamStop != nil
					videoStreamMu.Unlock()
					if recovered {
						log.Println("VIDEO: recovery succeeded")
						return
					}
				}
				log.Println("VIDEO: recovery gave up")
			}()
		}

		// Video transport is over: release the camera back to the idle
		// detection profile so it stays initialized but quiet until the
		// next video session or motion detection takes it.
		_ = switchMotionCamera(detectionCapture)

	}()
}

// mipiServicePID reports whether the capture service is actually alive.
// The tdl_mipi wrapper is only a launcher: it backgrounds tinyvisionIpcV1 and
// exits in ~50 ms, so the wrapper's exit says nothing about the camera.
func mipiServicePID() string {
	out, err := exec.Command("pidof", "tinyvisionIpcV1").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// startMIPICamera starts the MIPI camera for a WebRTC video session.
// The camera has exactly one managed owner: switchMotionCamera. A video
// session takes the 640x480@20 profile through startMotionVideo; when the
// session ends the camera is released back to the idle detection profile.
// The old tdl_mipi service path is gone: it left an unmanaged
// tinyvisionIpcV1 behind, and the motion switch then refused to start
// ("camera is owned by another process") - the camera_start_failed seen
// after any video session.
func startMIPICamera(dc *webrtc.DataChannel) {
	startMotionVideo(dc)
}

func connectMIPIRTSPWhenReady(dc *webrtc.DataChannel) {
	const mipiURL = "rtsp://127.0.0.1/live"

	sendJSONToPC(dc, map[string]interface{}{
		"cmd":    "mipi_video_status",
		"status": "waiting_rtsp",
		"url":    mipiURL,
	})

	// Do not use a fixed long sleep. Poll the local RTSP port so we only
	// wait as long as the MIPI service actually needs to become ready.
	for i := 0; i < 20; i++ {
		if dc.ReadyState() != webrtc.DataChannelStateOpen {
			// Data channel closed while waiting for RTSP: video never starts,
			// release the transport claim from start_mipi.
			videoTransportActive.Store(false)
			return
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:554", 300*time.Millisecond)
		if err == nil {
			conn.Close()
			log.Println("MIPI: local RTSP endpoint is ready")
			showOLEDLines("MIPI", "RTSP READY", "CONNECTING", "")
			sendJSONToPC(dc, map[string]interface{}{
				"cmd":    "mipi_video_status",
				"status": "rtsp_ready",
				"url":    mipiURL,
			})

			// Use exactly the same proven RTSP -> WebRTC path as external
			// RTSP cameras.
			stopRTSPStream()
			time.Sleep(500 * time.Millisecond)
			if dc.ReadyState() != webrtc.DataChannelStateOpen {
				return
			}
			cf.RtspURL = mipiURL
			startRTSPVideoToWebRTC(mipiURL, "MIPI", currentVideoTrack, dc)
			return
		}

		time.Sleep(500 * time.Millisecond)
	}

	log.Println("MIPI: RTSP endpoint did not become ready within 10 seconds")
	videoTransportActive.Store(false)
	showOLEDLines("MIPI", "RTSP TIMEOUT", "FAILED", "")
	sendJSONToPC(dc, map[string]interface{}{
		"cmd":    "mipi_video_status",
		"status": "failed",
		"reason": "rtsp_not_ready",
		"url":    mipiURL,
	})
}

func handleJSONCommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	cmd, _ := message["cmd"].(string)
	if cmd == "" {
		cmd, _ = message["type"].(string)
	}
	if handleOTACommand(message, dc) {
		return true
	}

	// KVM / HID 远程键鼠（cmd 以 kvm 开头），先把这条通道处理掉
	if handleKVMCommand(message, dc) {
		return true
	}

	// 按键录音（cmd = audio_rec / audio_rec_start / audio_rec_stop / audio_rec_status）
	if handleAudioCommand(message, dc) {
		return true
	}

	switch cmd {
	case "pc_smb_connect", "pc_smb_disconnect", "pc_smb_list", "pc_smb_download":
		handlePCSMBCommand(message, dc)
		return true
	case "download_file":
		startNanodoFileDownload(message, dc)
		return true
	case "file_download_ready", "file_download_ack", "file_download_complete", "file_download_cancel":
		handleNanodoFileDownloadControl(message)
		return true
	case "customer_message":
		handleCustomerMessage(message, dc)
		return true
	case "customer_wav":
		handleCustomerWAV(message, dc)
		return true
	case "scan_rtsp", "search_rtsp", "discover_rtsp":
		showOLEDLines("PC CMD", "SCAN RTSP", "START", "")
		go func() {
			cameras := scanRTSPCameras()
			sendRTSPListToPC(dc, cameras)
		}()
		return true

	case "start_mipi", "open_mipi", "connect_mipi":
		// MIPI is deliberately started only by this WebApp command.
		// The URL is fixed because tdl_mipi publishes locally.
		log.Println("MIPI: start_mipi command received")
		// Single-task rule: no WebRTC video while a local compute
		// task (gauge read, NPU, detection) holds the flag.
		if localComputeBlocked("start_mipi") {
			showOLEDLines("PC CMD", "START MIPI", "TASK BUSY", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "mipi_video_status", "status": "failed", "reason": "task_busy"})
			return true
		}
		// ON DUTY is the same level as ARM: no video while the board
		// has an assigned job. Close duty first, then connect.
		if dutyBlocked("start_mipi") {
			showOLEDLines("PC CMD", "START MIPI", "ON DUTY", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "mipi_video_status", "status": "failed", "reason": "on_duty"})
			return true
		}
		// One VIN at a time: drop any external RTSP stream and any leftover
		// capture service first, otherwise the driver re-enters a dirty state
		// and the first frames after the switch are already broken.
		stopRTSPStream()
		stopMIPICamera()
		// Video transport and motion detection are mutually exclusive on this
		// box. Claim the publisher now so the detection decoder drops out before
		// the capture process is asked for a second consumer.
		videoTransportActive.Store(true)
		showOLEDLines("PC CMD", "START MIPI", "WAIT RTSP", "")
		go startMIPICamera(dc)
		return true

	case "start_rtsp", "open_rtsp", "connect_rtsp":
		if localComputeBlocked("start_rtsp") {
			showOLEDLines("PC CMD", "START RTSP", "TASK BUSY", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "task_busy"})
			return true
		}
		if dutyBlocked("start_rtsp") {
			showOLEDLines("PC CMD", "START RTSP", "ON DUTY", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "on_duty"})
			return true
		}
		rtspURL, _ := message["url"].(string)
		if rtspURL == "" {
			rtspURL, _ = message["rtsp_url"].(string)
		}
		if rtspURL == "" {
			log.Println("VIDEO: start_rtsp command missing url")
			showOLEDLines("PC CMD", "START RTSP", "NO URL", "")
			sendJSONToPC(dc, map[string]interface{}{"cmd": "rtsp_video_status", "status": "failed", "reason": "missing_url"})
			return true
		}

		stopRTSPStream()
		// Release the local camera first: tinyvisionIpcV1 must not hold VIN
		// while a network camera stream is being decoded.
		stopMIPICamera()
		time.Sleep(500 * time.Millisecond)
		log.Println("VIDEO: start_rtsp command received, url=", rtspURL)
		showOLEDLines("PC CMD", "START RTSP", rtspURL, "")
		videoTransportActive.Store(true)
		cf.RtspURL = rtspURL
		startRTSPVideoToWebRTC(rtspURL, "RTSP", currentVideoTrack, dc)
		return true

	case "stop_rtsp", "close_rtsp":

		log.Println("VIDEO: stop_rtsp command received")

		showOLEDLines("nanodo", "wait_ai_agent ", "scan_rtsp", "")

		stopRTSPStream()

		sendJSONToPC(dc, map[string]interface{}{
			"cmd":    "rtsp_video_status",
			"status": "stopped",
		})

		// Plain stop_rtsp keeps the capture service alive, but start_rtsp releases
		// it: one video source owns VIN at a time.
		return true

	case "play_audio":
		fileName, _ := message["file"].(string)
		if fileName != "alarm.wav" {
			log.Printf("AUDIO: unsupported file=%s", fileName)
			sendJSONToPC(dc, map[string]interface{}{
				"type":  "audio_status",
				"ok":    false,
				"file":  fileName,
				"error": "unsupported audio file",
			})
			return true
		}

		filePath := "/home/res/audio/alarm.wav"
		if _, err := os.Stat(filePath); err != nil {
			log.Printf("AUDIO: alarm file not found: %v", err)
			sendJSONToPC(dc, map[string]interface{}{
				"type":  "audio_status",
				"ok":    false,
				"file":  fileName,
				"error": "audio file not found",
			})
			return true
		}

		log.Println("AUDIO: play alarm.wav")
		playAudio(filePath)
		sendJSONToPC(dc, map[string]interface{}{
			"type": "audio_status",
			"ok":   true,
			"file": fileName,
		})
		return true

	case "onvif_ptz":

		go handleONVIFPTZCommand(message, dc)

		return true

	}
	return false
}

func init() {
	log.Println("NanoDo firmware starting")

	verbose = flag.Bool("verbose", false, "enable runtime log")
	flag.BoolVar(&hasmodule, "module", true, "report 4G module status")
	flag.BoolVar(&hasmodule, "m", true, "report 4G module status (shorthand)")
	if strings.HasSuffix(os.Args[0], ".test") {
		// go test harness: flag parsing and board config load are
		// skipped so unit tests can run off-board. On the board
		// argv[0] is the firmware path, never a .test binary.
		return
	}
	flag.Parse()

	data, err := os.ReadFile(ConfigPath)
	if err != nil {
		log.Fatalf("Read yaml File err: %v ", err)
	}

	err = yaml.Unmarshal(data, &cf)
	if err != nil {
		log.Fatalf("Unmarshal err: %v", err)
	}
	log.Printf("Current conf: SN=%s VidSrc=%s SURL=%s (signalingKey %s)", cf.SN, cf.VidSrc, cf.SURL, map[bool]string{true: "set", false: "MISSING"}[cf.SignalingKey != ""])

	if cf.SURL == "" || cf.VidSrc == "" {
		log.Fatalf("Please check conf.yaml, exit.")
	}

	if cf.VidSrc == "mipi" {
		// MIPI is intentionally NOT started here.
		// The WebApp sends start_mipi when the user selects MIPI Camera.
		log.Println("Current video source is mipi. Manual WebApp start is enabled.")
		cf.RtspURL = "rtsp://127.0.0.1/live"
	}

	chipid, err := os.ReadFile(CHIPPath)
	if err != nil {
		log.Printf("Read modem imei err %v \n", err)
	}
	idStr := strings.TrimSpace(string(chipid))
	if idStr != "" {
		cf.SN = idStr
		log.Println("CHIP SN: " + cf.SN)
	}
}

// ========================================================== 网络时间同步 ============================================
func startNetworkTimeSync() {
	go func() {
		servers := []string{"pool.ntp.org", "time.google.com", "time.cloudflare.com"}
		for {
			for _, server := range servers {
				log.Printf("TIME: syncing system time from %s ...", server)
				cmd := exec.Command("ntpclient", "-s", "-h", server)
				output, err := cmd.CombinedOutput()
				if err == nil {
					log.Printf("TIME: system time synchronized successfully: %s",
						time.Now().Format("2006-01-02 15:04:05 MST"))
					if len(output) > 0 {
						log.Printf("TIME: ntpclient: %s", strings.TrimSpace(string(output)))
					}
					return
				}
				if len(output) > 0 {
					log.Printf("TIME: sync failed from %s: %v, output=%s",
						server, err, strings.TrimSpace(string(output)))
				} else {
					log.Printf("TIME: sync failed from %s: %v", server, err)
				}
				time.Sleep(2 * time.Second)
			}
			log.Println("TIME: network/NTP not ready, retry in 10 seconds")
			time.Sleep(10 * time.Second)
		}
	}()
}

// waitForNetwork 等 eth0/wlan0 拿到 IPv4。S20 早拉起时 WiFi 要 40 秒左右才关联，
// 信令拨号必须等它，否则会直接落到离线模式。用单调时钟计时，NTP 校时跳变不影响超时。
func waitForNetwork(timeout time.Duration) bool {
	start := time.Now()
	for {
		if iface, ip := getSSHLocalIP(); ip != "" {
			log.Printf("NET: 网络就绪 %s=%s（等待 %.1f 秒）", iface, ip, time.Since(start).Seconds())
			return true
		}
		if time.Since(start) >= timeout {
			log.Printf("NET: 等待网络超时 %.0f 秒，按离线模式继续", timeout.Seconds())
			return false
		}
		time.Sleep(1 * time.Second)
	}
}

// internetTarget 返回外网探测的首选目标：就用信令服务器，因为那才是设备真正
// 依赖的那条路。SURL 解析失败时退回已知地址，绝不让探测把程序带崩。
func internetTarget() string {
	s := cf.SURL
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/"); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "54.176.172.85:3000"
	}
	if !strings.Contains(s, ":") {
		s += ":443"
	}
	return s
}

// probeInternet 判断外网是否真可达：先连信令服，失败再退到 8.8.8.8:53。
// 两者都连不上才判离线。每次只建一个短连接、成功即关，不留常驻 socket，
// 也不缓存任何东西——55 MB 的板子上这是最轻的判法。
func probeInternet() bool {
	for _, addr := range []string{internetTarget(), "8.8.8.8:53"} {
		conn, err := net.DialTimeout("tcp", addr, 4*time.Second)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

// refreshLED 把蓝灯收敛到三档中的当前一档：
// 信令在线 → 闪；只有外网通 → 常亮；都不通 → 不亮。
func refreshLED() {
	switch {
	case mqttSignalOnline.Load():
		signal.SetLED(signal.LEDBlink)
	case internetUp.Load():
		signal.SetLED(signal.LEDSolid)
	default:
		signal.SetLED(signal.LEDOff)
	}
}

// mqttConfigPath 与 mqtt_channel.go 里的取法保持一致，用来判断 MQTT 是否启用。
func mqttConfigPath() string {
	if p := os.Getenv("NANODO_MQTT_CONFIG"); p != "" {
		return p
	}
	return "/usr/local/bin/mqtt.json"
}

// waitMQTTConnected 等 MQTT 真正连上，最多 timeout；超时不算失败，后台还会自己重连。
func waitMQTTConnected(timeout time.Duration) bool {
	start := time.Now()
	for {
		if ch := mqttActive.Load(); ch != nil && ch.Connected() {
			log.Printf("BOOT: 阶段2 MQTT 已连接（%.1f 秒）", time.Since(start).Seconds())
			return true
		}
		if time.Since(start) >= timeout {
			log.Printf("BOOT: 阶段2 等待 MQTT 超时 %.0f 秒，继续启动（后台自动重连）", timeout.Seconds())
			return false
		}
		time.Sleep(1 * time.Second)
	}
}

func main() {

	// ===== 日志初始化（必须在最前）=====
	log.SetOutput(boundedlog.New("nanodo.log"))

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	// ===== 日志初始化结束 =====

	// ===== 调试/演示用：<程序> bootanim 只重播一遍开机动画后退出，不启动常驻功能 =====
	if len(os.Args) > 1 && os.Args[1] == "bootanim" {
		playBootAnimationOnce()
		return
	}

	// ===== 开机动画：程序启动第一时间点亮 OLED，播 5 秒 nanodo 形象动画 =====
	// 同时播 ready.wav（playAudio 内部是 goroutine + tinyplay，不会阻塞动画）
	playAudio("/home/res/audio/ready.wav")
	playBootAnimationOnce()

	// ===== 动画之后整屏显示 chipid（ID=值），让用户直接看到这台设备的编号 =====
	playChipIDPageOnce()

	// ===== 分阶段启动（顺序固定，不要打乱）：① 确认联网 → ② MQTT → ③ 信令 =====
	// 程序被 S20 提前到开机 6.8 秒拉起，而 WiFi 要 40 秒左右才关联，
	// 所以后面所有联网动作都必须排在这一步之后，否则会一开机就落到离线模式。
	showOLEDLines("NANODO", "STEP1 NETWORK", "WAIT FOR WIFI", "")
	if waitForNetwork(45 * time.Second) {
		log.Println("BOOT: 阶段1 网络已就绪")
		// 联网就绪语音。netvoice 版行为：网络确认就绪后立刻播 net-ready.wav。
		// 2026-11-24 与板上二进制（md5 b490257c...）对齐；只在成功分支播，离线不播。
		playAudio("/home/res/audio/net-ready.wav")
	} else {
		log.Println("BOOT: 阶段1 网络未就绪，先继续（MQTT/信令都会自己重试）")
	}

	// 网络通了才校准时间（NTP 也要网络）
	startNetworkTimeSync()

	// 阶段2：MQTT（内部自带 5s/30s 重连）；只有配置存在时才等它连上
	showOLEDLines("NANODO", "STEP2 MQTT", "CONNECTING", "")
	startMQTTChannel(cf.SN)
	if _, e := os.Stat(mqttConfigPath()); e == nil {
		waitMQTTConnected(20 * time.Second)
	} else {
		log.Println("BOOT: 阶段2 跳过（没有 mqtt.json）")
	}

	// 阶段2.5：Muse device link（Release Two）。内部自带重连/退避；没有配对状态时只慢轮询等待，不阻塞主流程。
	startMuseLink()

	// KVM：把内置的 HID 守护/启动脚本写进板子，并确保 USB gadget 已绑上 UDC、角色为 device
	startKVMSetup()

	//初始化扩展GPIO
	if _, err := host.Init(); err != nil {
		log.Println("Failed to init host drivers!!")
	}

	// GPIO1和GPIO3作为按键输入；GPIO2仍保持原来的输出功能。
	pGPIO2 := gpioreg.ByName(extGPIO2Pin)
	if pGPIO2 != nil {
		if err := pGPIO2.Out(gpio.High); err != nil {
			log.Printf("GPIO2 output initialization failed: %v", err)
		}
	} else {
		log.Printf("Failed to get GPIO pin by name: %s", extGPIO2Pin)
	}

	leftButton = gpioreg.ByName(extGPIO1Pin)
	if leftButton == nil {
		log.Printf("Left button GPIO not found: %s", extGPIO1Pin)
	} else {
		err := leftButton.In(gpio.Float, gpio.NoEdge)
		if err != nil {
			log.Printf("Left button input initialization failed: %v", err)
			leftButton = nil
		} else {
			log.Printf(
				"Left button ready: GPIO=%s initial=%v",
				extGPIO1Pin,
				leftButton.Read(),
			)
		}
	}

	rightButton = gpioreg.ByName(extGPIO3Pin)
	if rightButton == nil {
		log.Printf("Right button GPIO not found: %s", extGPIO3Pin)
	} else {
		err := rightButton.In(gpio.Float, gpio.NoEdge)
		if err != nil {
			log.Printf("Right button input initialization failed: %v", err)
			rightButton = nil
		} else {
			log.Printf(
				"Right button ready: GPIO=%s initial=%v",
				extGPIO3Pin,
				rightButton.Read(),
			)
		}
	}

	startButtonMonitor()

	//初始化串口
	mode := &serial.Mode{
		BaudRate: cf.BaudRate,
	}
	port, err := serial.Open(cf.Com, mode)
	if err != nil {
		log.Fatal(err)
	}
	defer port.Close()

	//============================================初始化 I2C， mcp oled
	// 初始化 I2C 总线（修复多返回值问题）
	i2cBus, err := i2creg.Open("/dev/i2c-2")
	if err != nil {
		log.Fatalf("Failed to open I2C bus: %v", err)
	}
	defer i2cBus.Close()

	log.Printf("main程序------------第4步：初始化I2C成功 ")

	//128x32的OLED初始化
	//oled := NewOLED128x32(i2cBus, 0x3C) // 需确保NewOLED128x32函数适配128x32
	oled = NewOLED128x32(i2cBus, 0x3C) // apr 11
	oledInitErr := initI2CDeviceWithTimeout("OLED128x32", func() error {
		return oled.Init()
	})
	if oledInitErr != nil {
		// 无屏（未焊接/损坏）只告警，不退出：置空 oled，界面相关调用全部空转，
		// MQTT、视频、按键、LED 等其余功能照常运行。
		log.Printf("WARN: OLED128x32 未接好（%v），进入无屏模式继续运行", oledInitErr)
		oled = nil
	} else {
		log.Printf("main程序------------第8步：OLED 初始化成功 ")
		showOLEDStatus("OLED INIT", "OK")
	}
	startOLEDConnectionRefresh()
	time.Sleep(1 * time.Second)

	// Skip public IP query to avoid long boot delay.
	// If signal server connects, network is already OK for nanodo.
	log.Println("NET: Skip public IP query. Start RTC directly.")
	showOLEDLines("NETWORK", "SKIP PUBLIC IP", "NEXT: RTC", "")
	time.Sleep(1 * time.Second)
	showOLEDStatus("INIT", "PWM UART")

	////////////////////////////////////////////////////////////////////////// MAVLink 降落命令（44字节）
	landingCmd := []byte{
		0xFD, 0x20, 0x00, 0x00, 0xBF, 0xFF, 0xBE, 0x4C, 0x00, 0x00, 0x00, 0x00,
		0x80, 0x3F, 0x00, 0x00, 0x10, 0x41, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0xB0, 0x00, 0x01, 0x01, 0x73, 0x41}

	// 定义 MAVLink 返航命令
	rtlCmd := []byte{
		0xFD, 0x20, 0x00, 0x00, 0x25, 0xFF, 0xBE, 0x4C, 0x00, 0x00, 0x00, 0x00,
		0x80, 0x3F, 0x00, 0x00, 0xC0, 0x40, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0xB0, 0x00, 0x01, 0x01, 0x44, 0xDC,
	}

	/////////////////////////////////////////////////////////////////////// 初始化5路舵机和1路ESC的PWM信号
	pwm8, err := pwmsysfs.NewAWPWMPin("PE8") // 舵机1
	if err != nil {
		log.Fatal(err)
	}
	defer pwm8.Close()
	pwm8.SetPWMFreq(50)
	pwm8.SetPolarity(true)
	pwm8.Enable()
	defer pwm8.Disable()
	byte_to_pwm[0x01] = pwm8
	// 设置舵机1初始值
	setServoAngle(pwm8, servo1InitialAngle) // 使用变量设置初始角度

	pwm9, err := pwmsysfs.NewAWPWMPin("PE9") // ESC
	if err != nil {
		log.Fatal(err)
	}
	defer pwm9.Close()
	pwm9.SetPWMFreq(50)
	pwm9.SetPolarity(true)
	pwm9.Enable()
	defer pwm9.Disable()
	byte_to_pwm[0x06] = pwm9
	// 设置ESC初始值
	setESCValue(pwm9, byte(escInitialValue)) // 使用变量设置ESC初始值

	pwm10, err := pwmsysfs.NewAWPWMPin("PE10") // 舵机2
	if err != nil {
		log.Fatal(err)
	}
	defer pwm10.Close()
	pwm10.SetPWMFreq(50)
	pwm10.SetPolarity(true)
	pwm10.Enable()
	defer pwm10.Disable()
	byte_to_pwm[0x02] = pwm10
	// 设置舵机2初始值
	setServoAngle(pwm10, servo2InitialAngle) // 使用变量设置初始角度

	pwm6, err := pwmsysfs.NewAWPWMPin("PH13") // 舵机3
	if err != nil {
		log.Fatal(err)
	}
	defer pwm6.Close()
	pwm6.SetPWMFreq(50)
	pwm6.SetPolarity(true)
	pwm6.Enable()
	defer pwm6.Disable()
	byte_to_pwm[0x03] = pwm6
	// 设置舵机3初始值
	setServoAngle(pwm6, servo3InitialAngle) // 使用变量设置初始角度

	pwm7, err := pwmsysfs.NewAWPWMPin("PH14") // 舵机4
	if err != nil {
		log.Fatal(err)
	}
	defer pwm7.Close()
	pwm7.SetPWMFreq(50)
	pwm7.SetPolarity(true)
	pwm7.Enable()
	defer pwm7.Disable()
	byte_to_pwm[0x04] = pwm7
	// 设置舵机4初始值
	setServoAngle(pwm7, servo4InitialAngle) // 使用变量设置初始角度

	pwm0, err := pwmsysfs.NewAWPWMPin("PH0") // 舵机5
	if err != nil {
		log.Fatal(err)
	}
	defer pwm0.Close()
	pwm0.SetPWMFreq(50)
	pwm0.SetPolarity(true)
	pwm0.Enable()
	defer pwm0.Disable()
	byte_to_pwm[0x05] = pwm0
	// 设置舵机5初始值
	setServoAngle(pwm0, servo5InitialAngle) // 使用变量设置初始角度

	showOLEDStatus("INIT", "PWM READY")
	time.Sleep(1 * time.Second)

	//开启RTC图传和控制
	showOLEDStatus("RTC", "PREPARE")
	signalingURL := cf.SURL
	roomID := cf.SN + ".rtc"
	//idStr := "18561c0f01967"
	//roomID := idStr + ".rtc"
	opts := signal.DefaultOptions()
	opts.SignalingKey = cf.SignalingKey
	if cf.SignalingKey == "" {
		log.Fatalf("conf.yaml missing signalingKey, exit.")
	}

	conn := signal.NewConnection(signalingURL, roomID, opts, *verbose, false)
	//defer conn.Disconnect()  427 改 没联网时， 就不会程序死了

	iceConnectedCtx, iceConnectedCtxCancel := context.WithCancel(context.Background())

	var dc *webrtc.DataChannel
	conn.OnOpen(func(metadata *interface{}) {
		mqttSignalOnline.Store(true)
		refreshLED()

		log.Printf("RTC: Connecting")
		showOLEDLines("NANODO", "SIGNAL ONLINE", "PREPARE DATA CH", "")

		dc, err = conn.CreateDataChannel("DC4WX", nil)
		if err != nil {
			log.Println("RTC: no up computer yet.")
			showOLEDLines("NANODO", "SIGNAL ONLINE", "WAIT APP", "")
			return
		}
		log.Printf("RTC: CreateDataChannel: label=%s, id=%d", dc.Label(), dc.ID())
		showOLEDLines("NANODO", "SIGNAL ONLINE", "WAIT APP", "")

		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			//log.Printf("RTC: Message from DataChannel '%s': % X", dc.Label(), msg.Data)
			handleMessage(msg.Data, port, pwm9, dc)
		})
		dc.OnOpen(func() { setActiveDC(dc); otaStatus(dc) })
	})

	conn.OnDataChannel(func(d *webrtc.DataChannel) {

		log.Printf("RTC: New DataChannel label=%s, id=%d", d.Label(), d.ID())
		showOLEDLines("PC CONNECT", "DATA CH", d.Label(), "WAIT CMD")

		dc = d
		setActiveDC(d)
		dc.OnOpen(func() {
			log.Printf("RTC: DataChannel open label=%s", d.Label())
			showOLEDLines("PC CONNECT", "DATA CH OPEN", "WAIT CMD", "")
			setActiveDC(d)
			otaStatus(d)
		})

		dc.OnMessage(func(msg webrtc.DataChannelMessage) {
			//log.Printf("RTC: Message from DataChannel '%s': % X", dc.Label(), msg.Data)
			handleMessage(msg.Data, port, pwm9, dc)
		})
	})

	conn.OnConnect(func(videoTrack, audioTrack *webrtc.TrackLocalStaticSample) {
		mqttAppConnected.Store(true)
		if localComputeFlag.Load() {
			_, owner, _ := localComputeState()
			log.Printf("LOCALCOMPUTE: peer connected while flag held by %s — video starts will be rejected task_busy until it clears", owner)
		}
		currentVideoTrack = videoTrack
		// 新增：允许下一次断开处理
		disconnectHandled = false
		reconnecting = false

		iceConnectedCtxCancel()
		log.Println("RTC: ICE is connected.")
		showOLEDLines("NANODO", "APP CONNECTED", "WAIT CMD", "")

		// 重新启用 ESC 输出（pwm9）
		err := pwm9.Enable()
		if err != nil {
			log.Println("Failed to re-enable PWM9:", err)
		} else {
			log.Println("PWM9 re-enabled after reconnection.")
		}

		log.Println("VIDEO: RTSP auto start is disabled. Waiting for PC DataChannel task.")
		if false {
			go func() {
				//c := gortsplib.Client{}   //  为了让 ZR10 相机能出图，2025年 11月14日 改， 注释掉这一行！！！！！！
				//  gpt的建议 先定义一个变量 tr，把 TransportTCP 赋值给它
				tr := gortsplib.TransportTCP //  for zr10

				// 然后把这个变量的地址传给 Client
				c := gortsplib.Client{ //  for zr10
					Transport: &tr, //  for zr10
				} //  for zr10

				// parse URL
				log.Println("VIDEO: Connecting to RTSP server at " + cf.RtspURL)
				u, err := url.Parse(cf.RtspURL)
				if err != nil {
					panic(err)
				}

				// connect to the server
				err = c.Start(u.Scheme, u.Host)
				if err != nil {
					panic(err)
				}
				defer c.Close()

				// find published medias
				medias, baseURL, _, err := c.Describe(u)
				if err != nil {
					panic(err)
				}

				// find the H264 media and format
				var forma *format.H264
				medi := medias.FindFormat(&forma)
				if medi == nil {
					panic("media not found")
				}

				// // setup RTP/H264->H264 decoder
				rtpDec := forma.CreateDecoder()

				// // setup H264->MPEGTS muxer
				// mpegtsMuxer, err := newMPEGTSMuxer(forma.SafeSPS(), forma.SafePPS())
				// if err != nil {
				// 	panic(err)
				// }

				// setup a single media
				_, err = c.Setup(medi, baseURL, 0, 0)
				if err != nil {
					panic(err)
				}

				annexbNALUStartCode := []byte{0x00, 0x00, 0x00, 0x01}
				var previousTime time.Duration

				// called when a RTP packet arrives
				c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
					// // extract NALUs from RTP packets
					// // DecodeUntilMarker is necessary for the DTS extractor to work
					nalus, pts, err := rtpDec.DecodeUntilMarker(pkt)
					if err != nil {
						if err != rtph264.ErrNonStartingPacketAndNoPrevious && err != rtph264.ErrMorePacketsNeeded {
							log.Printf("VIDEO ERR: %v", err)
						}
						return
					}

					// // encode H264 NALUs into MPEG-TS
					// mpegtsMuxer.encode(nalus, pts)

					// if err = videoTrack.WriteRTP(pkt); err != nil {
					// 	log.Printf("ERR: %v", err)
					// }

					for _, nalu := range nalus {

						naluType := nalu[0] & 0x1f
						if naluType == 5 {
							nalu = append(annexbNALUStartCode, []uint8(nalu)...)
							nalu = append(forma.SafePPS(), []uint8(nalu)...)
							nalu = append(annexbNALUStartCode, []uint8(nalu)...)
							nalu = append(forma.SafeSPS(), []uint8(nalu)...)
							nalu = append(annexbNALUStartCode, []uint8(nalu)...)
						}

						bufferDuration := pts - previousTime
						previousTime = pts
						// log.Printf("pts: %d, preTime: %d, duration: %d",pts, previousTime, bufferDuration)
						if err = videoTrack.WriteSample(media.Sample{Data: nalu, Duration: bufferDuration}); err != nil {
							log.Printf("VIDEO ERR: %v", err)
						}

					}

				})

				// start playing
				_, err = c.Play(nil)
				if err != nil {
					panic(err)
				}

				// wait until a fatal error
				panic(c.Wait())

			}()
		}
	})

	conn.OnDisconnect(func(reason string, err error) {
		mqttSignalOnline.Store(false)
		mqttAppConnected.Store(false)
		webRTCDataActivity.Store(false)
		clearCustomerWAV()
		// 信令掉了但外网可能还好：这里立刻重判档位，灯会从"闪"退到"常亮"，
		// 一眼就能区分是网络断了还是只有信令没连上。
		refreshLED()
		if disconnectHandled {
			log.Println("RTC: OnDisconnect ignored, already handled.")
			return
		}
		disconnectHandled = true

		dc = nil
		closePCSMBOnWebRTCDisconnect()
		stopRTSPStream()
		currentVideoTrack = nil

		if oled != nil {
			showOLEDLines("RTC DISCONNECT", reason, "WAIT RECONNECT", "")
		}

		pwm9.Disable()
		log.Println("disconnect: esc pwm disable")

		if disconn_mode == 1 {
			_, err = port.Write(landingCmd)
			if err != nil {
				log.Println("UART: Failed to send landing command:", err)
			} else {
				log.Println("UART: Sent landing command due to disconnect.")
			}
		} else {
			_, err = port.Write(rtlCmd)
			if err != nil {
				log.Println("UART: Failed to send return-to-home command:", err)
			} else {
				log.Println("UART: Sent return-to-home command due to disconnect.")
			}
		}

		log.Println("RTC: ICE is disconnected, keep program running and reconnect signal.")
		reconnectSignal(conn)

		return
	})

	/*  bf 0507 0951
	conn.OnBye(func() {
		dc = nil
		showOLEDLines("WEBAPP BYE", "ESC STOP", "", "")

		pwm9.Disable()
		log.Println(" web app close ： esc pwm  disable 20260126")
		// webrtc 断联后 发降落命令
		if disconn_mode == 1 {
			_, err = port.Write(landingCmd)
			if err != nil {
				log.Println("UART: Failed to send landing command:", err)
			} else {
				log.Println("UART: Sent landing command due to remote peer leaving.")
			}
			log.Fatalln("RTC: Remote peer left.")
		} else {
			// webrtc 断联后 发返航命令
			_, err = port.Write(rtlCmd)
			if err != nil {
				log.Println("UART: Failed to send return-to-home command:", err)
			} else {
				log.Println("UART: Sent return-to-home command due to remote peer leaving.")
			}
			log.Fatalln("RTC: Remote peer left.")
		}
	})
	*/

	conn.OnBye(func() {
		mqttAppConnected.Store(false)
		webRTCDataActivity.Store(false)
		clearCustomerWAV()
		if disconnectHandled {
			log.Println("RTC: OnBye ignored, already handled.")
			return
		}
		disconnectHandled = true

		dc = nil
		stopRTSPStream()
		currentVideoTrack = nil

		if oled != nil {
			showOLEDLines("WEBAPP BYE", "WAIT RECONNECT", "", "")
		}

		pwm9.Disable()
		log.Println("web app close: esc pwm disable")

		if disconn_mode == 1 {
			_, err = port.Write(landingCmd)
			if err != nil {
				log.Println("UART: Failed to send landing command:", err)
			} else {
				log.Println("UART: Sent landing command due to remote peer leaving.")
			}
		} else {
			_, err = port.Write(rtlCmd)
			if err != nil {
				log.Println("UART: Failed to send return-to-home command:", err)
			} else {
				log.Println("UART: Sent return-to-home command due to remote peer leaving.")
			}
		}

		log.Println("RTC: Remote peer left, keep program running and reconnect signal.")
		reconnectSignal(conn)

		return
	})

	// 开机被 S20 提前拉起时，WiFi 往往还没关联（实测 40 秒左右才拿到 IP）。
	// 这里先等网络就绪再拨信令，否则一拨就 "network is unreachable"，整机停在离线模式。
	showOLEDLines("NANODO", "CHECK NETWORK", "WAIT FOR WIFI", "")
	waitForNetwork(45 * time.Second)
	showOLEDLines("NANODO", "SIGNAL CONNECT", "PLEASE WAIT", "")
	err = conn.Connect()
	for attempt := 1; err != nil && attempt <= 2; attempt++ {
		log.Printf("RTC: 信令连接失败，%d 秒后重试（第 %d 次）: %v", 8*attempt, attempt, err)
		time.Sleep(time.Duration(8*attempt) * time.Second)
		err = conn.Connect()
	}
	if err != nil {
		log.Println("RTC: Failed to connect signal server, offline mode, err:", err)
		// 开机就连不上也一样：后台一直重试，不再停在离线模式。
		reconnectSignal(conn)

		if oled != nil {
			showOLEDLines("NANODO", "SIGNAL OFFLINE", "CHECK NETWORK", "")
			time.Sleep(5 * time.Second)
		}
	} else {
		log.Printf("RTC: log to /usr/local/bin  Successfully connected to signal server at %s with room ID %s\n", signalingURL, roomID)
	}

	log.Println("MAIN: post-connect, start background goroutines")

	// 外网探测驱动蓝灯的"常亮"档：30 秒一次，两个短连接，只在状态真的变化时才
	// 刷灯并打日志，所以稳态下这个 goroutine 除了定时器几乎没有开销。
	go func() {
		up := probeInternet()
		internetUp.Store(up)
		refreshLED()
		log.Printf("LED: 外网探测初始 %v（目标 %s）", up, internetTarget())

		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for range t.C {
			nv := probeInternet()
			if old := internetUp.Swap(nv); old != nv {
				log.Printf("LED: 外网状态 %v -> %v", old, nv)
				refreshLED()
			}
		}
	}()

	go func() {
		<-iceConnectedCtx.Done()
		buff := make([]byte, 1024)
		for {
			//log.Printf("UART: Read from %s\n", cf.Com)
			n, err := port.Read(buff)
			if err != nil {
				log.Println("ReadFromUART error:", err)
				continue
			}
			if n == 0 {
				continue
			}
			//log.Printf("UART: Read %d bytes: % X", n, buff[:n])

			if dc != nil {
				data := append([]byte{0xCC, 0x02, 0x02, 0xFB}, buff[:n]...)
				if err := sendWebRTCData(dc, data); err != nil {
					log.Println(err)
				}
			}
		}
	}()

	go func() {
		if !hasmodule {
			return
		}

		//用于监听4g模组发来的实时状态数据
		//udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("localhost"), Port: 6088})
		udpConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("localhost"), Port: 6088})
		if err != nil {
			// 6088 常被上一次实例或其它常驻进程占用；这里只跳过 4G 模组监听，不能让整个固件退出
			log.Println("UDP 6088 unavailable, skip 4G module listener:", err)
			return
		}
		defer udpConn.Close()

		var hassubmitted bool
		buff := make([]byte, 512)
		for {
			n, _, err := udpConn.ReadFromUDP(buff)
			if err != nil {
				log.Println("ReadFromUDP error:", err)
				continue
			}

			// log.Printf("Read %d bytes from %s", n, remoteAddr)
			if !hassubmitted {
				netStatus, gpsInfo, err := parseModuleInfo(buff[:n])
				if err != nil {
					log.Printf("Error parsing module info: %v", err)
				} else {
					log.Printf("netStatus: %s", netStatus)
					log.Printf("gpsInfo: %s", gpsInfo)
				}

				// err = uploadLogToServer(cf.SN, netStatus, gpsInfo)
				if err != nil {
					log.Printf("Failed to submit log to server: %v", err)
					if strings.Contains(err.Error(), "certificate has expired") {
						log.Println("Tyring to update time.")
						exec.Command("ntpclient", "-s", "-h", "pool.ntp.org").Start()
					}
				} else {
					log.Println("Log successfully uploaded.")
					hassubmitted = true
				}
			}

			if hassubmitted && dc != nil && n > 0 {
				//log.Println("Report 4G module signal status and gps info.")
				if err := sendWebRTCData(dc, buff[:n]); err != nil {
					log.Println("Send err:", err)
				}
			}
		}
	}()

	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		for range ticker.C {
			// 1. 注释/删除传感器读取逻辑*******************************************20260303***********************************为了去掉没有必要的数据读取
			// xg, yg, zg, err := readSC7A20(accel)
			// if err != nil {
			//     log.Printf("SC7A20 read error: %v", err)
			//     continue
			// }
			// data := fmt.Sprintf("ACC: X=%.2fg, Y=%.2fg, Z=%.2fg\r\n", xg, yg, zg)

			// 2. 注释/删除数据发送逻辑
			// if dc != nil {
			//     err := dc.SendText(data)
			//     if err != nil {
			//         // 原错误处理
			//     }
			// }

			// 可选：如果想确认协程还在运行，可加一行日志（也可以不加）
			// log.Println("协程正常运行，已关闭传感器读取和数据发送")
		}
	}()

	// Connection callbacks retain ownership of the status rows.

	// ready.wav 已在开机动画那一步同时播出，这里不再重复播，也不再空等 5 秒

	// Boot is complete. Show the local DHCP address so a user can SSH into NanoDo.
	// Prefer eth0; if Ethernet is unavailable, use wlan0.
	if iface, ip := getSSHLocalIP(); ip != "" {
		log.Printf("SSH: %s IP = %s", iface, ip)
		markFirmwareUpdateHealthy()
		// The fourth row already shows this IP on every page.
	} else {
		log.Println("SSH: no local IPv4 address found on eth0/wlan0")
		showOLEDLines("NANODO", "NO NETWORK", "CHECK WIFI", "")
	}

	// Camera: initialize at boot so it is alive and connected, but idle.
	// No FFmpeg and no motion analysis run until a video session or an
	// armed motion detection takes the camera (mutually exclusive).
	if err := switchMotionCamera(detectionCapture); err != nil {
		log.Printf("CAMERA: boot init failed: %v", err)
	} else {
		log.Println("CAMERA: boot init ok, idle in detection profile")
	}
	log.Println("MAIN: pre-waitInterrupt")
	waitInterrupt()

} // main

// 设置舵机角度
func setServoAngle(pwm pwmsysfs.PWMPin, angle float64) {
	minDuty := 0.5e-3 // 0.5 ms 对应最小角度
	maxDuty := 2.5e-3 // 2.5 ms 对应最大角度

	duty := minDuty + (angle/180.0)*(maxDuty-minDuty)        // 计算占空比
	pwm.SetPWM(time.Duration(20e6), time.Duration(duty*1e9)) // 20ms周期，占空比以纳秒为单位
}

// 设置ESC的值
func setESCValue(pwm pwmsysfs.PWMPin, value byte) {
	minDuty := 0.5e-3                                          // 0.5ms 对应最小值
	maxDuty := 2.5e-3                                          // 2.5ms 对应最大值
	duty := minDuty + (float64(value)/255.0)*(maxDuty-minDuty) // 计算占空比
	pwm.SetPWM(time.Duration(20e6), time.Duration(duty*1e9))   // 设置PWM
}

// 处理WebRTC发来的消息：pwm ， uart， gpio， udp， 内部设置 5种模式的消息 20260101 build ok
func handleMessage(cmd []byte, port serial.Port, esc *pwmsysfs.AWPWMPin, dc *webrtc.DataChannel) {

	if len(cmd) == 0 {
		return
	}

	webRTCDataActivity.Store(true)
	if receiveOTAChunk(cmd, dc) {
		return
	}

	if cmd[0] == '{' {
		var message map[string]interface{}
		if err := json.Unmarshal(cmd, &message); err == nil {
			if handleJSONCommand(message, dc) {
				return
			}
		} else {
			log.Printf("Invalid raw JSON message: %v", err)
		}
	}

	if len(cmd) >= 2 && cmd[0] == 0xEE && cmd[1] == 0xEE {
		// 移除前缀后解析JSON
		jsonData := cmd[2:]
		var message map[string]interface{}
		err := json.Unmarshal(jsonData, &message)
		if err == nil {
			if msgType, ok := message["type"].(string); ok && msgType == "changeDisconnectMode" {
				oldMode := disconn_mode
				disconn_mode = 1 - disconn_mode // 切换模式（0<->1）
				log.Printf("断联模式已切换: 旧值=%d -> 新值=%d", oldMode, disconn_mode)
				// 回复确认
				sendWebRTCData(dc, []byte(fmt.Sprintf(`{"type":"modeConfirmed","mode":%d}`, disconn_mode)))
				//return
			}
			if handleJSONCommand(message, dc) {
				return
			}
		} else {
			log.Printf("Invalid JSON message: %v", err)
		}
		//return
	}

	if len(cmd) < 2 {
		return
	}

	// control GPIO
	if cmd[0] == 0xCC && cmd[1] == 0x01 {
		pGPIO := gpioreg.ByName(byte_to_gpiopin[cmd[2]])
		if cmd[3] == 0xFA { //set
			if cmd[4] == 0x11 && len(cmd) == 5 {
				pGPIO.Out(gpio.High)
			} else if cmd[4] == 0x22 {
				pGPIO.Out(gpio.Low)
			}
		} else if cmd[3] == 0xFB && len(cmd) == 4 { //get
			if pGPIO.Read() == gpio.High {
				sendWebRTCData(dc, []byte{0xCC, 0x01, cmd[2], 0xFB, 0x11})
			} else {
				sendWebRTCData(dc, []byte{0xCC, 0x01, cmd[2], 0xFB, 0x22})
			}
		}
	}

	// control UART
	if cmd[0] == 0xCC && cmd[1] == 0x02 {
		//log.Printf("UART control command received: % X", cmd)
		if cmd[2] != 0x02 {
			log.Printf("UART device node only support ttyS3, please check your command!")
			return
		}
		if cmd[3] == 0xFA {
			if port != nil {
				port.Write(cmd[4:])
				/*if err != nil {
					log.Printf("UART: Write err: %v", err)
				}
				log.Printf("UART: Write %d bytes: % X", n, cmd[4:])*/
			}
		}
	}

	// control PWM
	if cmd[0] == 0xCC && cmd[1] == 0x03 {
		pwm, ok := byte_to_pwm[cmd[2]]
		if !ok {
			log.Printf("PWM not found, please check your command!")
			return
		}
		if cmd[3] == 0xFA { //set
			if pwm != esc {
				setServoAngle(pwm, float64(cmd[4])*180.0/255.0)
			} else {
				setESCValue(pwm, cmd[4])
			}
		}
	}

	// 修改 handleMessage 函数最后一段
	if cmd[0] == 0xCC && cmd[1] == 0x04 {
		if len(cmd) > 2 {
			// 改为异步执行，避免阻塞其他控制指令
			go func() {
				resp, err := SendUDP(cmd[2:], ptzIP, ptzPort)
				if err == nil && len(resp) > 0 {
					// ⭐ 将云台返回的数据打包发回 WebRTC 前端
					backData := append([]byte{0xCC, 0x04}, resp...)
					if dc != nil {
						sendWebRTCData(dc, backData)
					}
				}
			}()
		}
		return
	}

}

func parseModuleInfo(data []byte) (string, string, error) {
	var moduleInfo module
	if err := json.Unmarshal(data, &moduleInfo); err != nil {
		return "", "", fmt.Errorf("failed to parse module info: %v", err)
	}

	mccmnc := strings.Split(moduleInfo.Mccmnc, "-")
	netStatus := map[string]string{
		"ConnectionStatus": moduleInfo.ConnStat,
		"NetworkType":      moduleInfo.NetAct,
		"MCC":              mccmnc[0],
		"MNC":              mccmnc[1],
		"PCI":              moduleInfo.PcellID,
		"Band":             moduleInfo.Freqband,
		"RSRP":             moduleInfo.Rsrp + " dBm",
		"RSRQ":             moduleInfo.Rsrq + " dB",
		"SNR":              moduleInfo.Sinr,
	}

	gpsInfo := map[string]string{
		"Latitude":  moduleInfo.Latitude,
		"Longitude": moduleInfo.Longitude,
		"Altitude":  moduleInfo.Altitude,
	}

	netStatusJSON, err := json.Marshal(netStatus)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal netStatus: %v", err)
	}

	gpsInfoJSON, err := json.Marshal(gpsInfo)
	if err != nil {
		return "", "", fmt.Errorf("failed to marshal gpsInfo: %v", err)
	}

	return string(netStatusJSON), string(gpsInfoJSON), nil
}

/*func submitToServer(data map[string]string) error {
	const serverURL = "https://www.wirelessx.io/api.php" // 替换为实际的服务器 URL

	// 将数据编码为 application/x-www-form-urlencoded 格式
	formData := neturl.Values{}
	for key, value := range data {
		formData.Set(key, value)
	}

	// 发送 HTTP POST 请求
	resp, err := http.PostForm(serverURL, formData)
	if err != nil {
		return fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected server response: %s", resp.Status)
	}

	log.Println("Log uploaded to SaaS server successfully.")
	return nil
}
*/
/*func uploadLogToServer(chipID, netStatus, gpsInfo string) error {
	// 准备要上传的数据
	data := map[string]string{
		"act":             "puffin_access_log",
		"operate":         "connected", // 此处为连接状态
		"puffin_id":       chipID,
		"connection_time": fmt.Sprintf("%d", time.Now().Unix()), // 使用 Unix 时间戳
		"disconnect_time": "",                                   // 空字符串
		"fourg_params":    netStatus,                            // 格式化 4G 参数为 JSON
		"gps_params":      gpsInfo,                              // 空 JSON 对象
		"source":          "soc",
	}

	// 提交日志到服务器
 //	return submitToServer(data)
}
*/

func waitInterrupt() {
	var endWaiter sync.WaitGroup
	endWaiter.Add(1)
	interruptChannel := make(chan os.Signal, 1)
	ossignal.Notify(interruptChannel, os.Interrupt)
	go func() {
		<-interruptChannel
		log.Printf("Interrupt")
		endWaiter.Done()
	}()
	endWaiter.Wait()
}

// 完整字库 apr09
var font8x8 = map[byte][8]byte{
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	'0': {0x00, 0x3C, 0x46, 0x4A, 0x52, 0x62, 0x3C, 0x00},
	'1': {0x00, 0x00, 0x42, 0x7E, 0x40, 0x00, 0x00, 0x00},
	'2': {0x00, 0x62, 0x52, 0x52, 0x52, 0x4E, 0x00, 0x00},
	'3': {0x00, 0x22, 0x42, 0x4A, 0x4A, 0x36, 0x00, 0x00},
	'4': {0x00, 0x10, 0x18, 0x14, 0x12, 0x7E, 0x10, 0x00},
	'5': {0x00, 0x2E, 0x4A, 0x4A, 0x4A, 0x32, 0x00, 0x00},
	'6': {0x00, 0x3C, 0x4A, 0x4A, 0x4A, 0x30, 0x00, 0x00},
	'7': {0x00, 0x02, 0x62, 0x12, 0x0A, 0x06, 0x00, 0x00},
	'8': {0x00, 0x34, 0x4A, 0x4A, 0x4A, 0x34, 0x00, 0x00},
	'9': {0x00, 0x0C, 0x52, 0x52, 0x52, 0x3C, 0x00, 0x00},
	'A': {0x00, 0x7C, 0x12, 0x12, 0x12, 0x7C, 0x00, 0x00},
	'B': {0x00, 0x7E, 0x4A, 0x4A, 0x4A, 0x34, 0x00, 0x00},
	'C': {0x00, 0x3C, 0x42, 0x42, 0x42, 0x24, 0x00, 0x00},
	'D': {0x00, 0x7E, 0x42, 0x42, 0x24, 0x18, 0x00, 0x00},
	'E': {0x00, 0x7E, 0x4A, 0x4A, 0x4A, 0x42, 0x00, 0x00},
	'F': {0x00, 0x7E, 0x0A, 0x0A, 0x0A, 0x02, 0x00, 0x00},
	'G': {0x00, 0x3C, 0x42, 0x4A, 0x4A, 0x3A, 0x00, 0x00},
	'H': {0x00, 0x7E, 0x08, 0x08, 0x08, 0x7E, 0x00, 0x00},
	'I': {0x00, 0x00, 0x42, 0x7E, 0x42, 0x00, 0x00, 0x00},
	'J': {0x00, 0x20, 0x40, 0x42, 0x3E, 0x02, 0x00, 0x00},
	'K': {0x00, 0x7E, 0x08, 0x14, 0x22, 0x40, 0x00, 0x00},
	'L': {0x00, 0x7E, 0x40, 0x40, 0x40, 0x40, 0x00, 0x00},
	'M': {0x00, 0x7E, 0x04, 0x18, 0x04, 0x7E, 0x00, 0x00},
	'N': {0x00, 0x7E, 0x04, 0x08, 0x10, 0x7E, 0x00, 0x00},
	'O': {0x00, 0x3C, 0x42, 0x42, 0x42, 0x3C, 0x00, 0x00},
	'P': {0x00, 0x7E, 0x12, 0x12, 0x12, 0x0C, 0x00, 0x00},
	'Q': {0x00, 0x3C, 0x42, 0x52, 0x22, 0x5C, 0x00, 0x00},
	'R': {0x00, 0x7E, 0x12, 0x12, 0x32, 0x4C, 0x00, 0x00},
	'S': {0x00, 0x24, 0x4A, 0x4A, 0x4A, 0x30, 0x00, 0x00},
	'T': {0x00, 0x02, 0x02, 0x7E, 0x02, 0x02, 0x00, 0x00},
	'U': {0x00, 0x3E, 0x40, 0x40, 0x40, 0x3E, 0x00, 0x00},
	'V': {0x00, 0x1E, 0x20, 0x40, 0x20, 0x1E, 0x00, 0x00},
	'W': {0x00, 0x7E, 0x20, 0x18, 0x20, 0x7E, 0x00, 0x00},
	'X': {0x00, 0x62, 0x14, 0x08, 0x14, 0x62, 0x00, 0x00},
	'Y': {0x00, 0x06, 0x08, 0x70, 0x08, 0x06, 0x00, 0x00},
	'Z': {0x00, 0x62, 0x52, 0x4A, 0x46, 0x42, 0x00, 0x00},
	'a': {0x00, 0x20, 0x54, 0x54, 0x54, 0x78, 0x00, 0x00},
	'b': {0x00, 0x7E, 0x48, 0x48, 0x48, 0x30, 0x00, 0x00},
	'c': {0x00, 0x38, 0x44, 0x44, 0x44, 0x20, 0x00, 0x00},
	'd': {0x00, 0x30, 0x48, 0x48, 0x48, 0x7E, 0x00, 0x00},
	'e': {0x00, 0x38, 0x54, 0x54, 0x54, 0x18, 0x00, 0x00},
	'f': {0x00, 0x08, 0x7C, 0x0A, 0x02, 0x04, 0x00, 0x00},
	'g': {0x00, 0x18, 0xA4, 0xA4, 0xA4, 0x7C, 0x00, 0x00},
	'h': {0x00, 0x7E, 0x08, 0x08, 0x08, 0x70, 0x00, 0x00},
	'i': {0x00, 0x00, 0x48, 0x7A, 0x40, 0x00, 0x00, 0x00},
	'j': {0x00, 0x40, 0x80, 0x80, 0x7A, 0x00, 0x00, 0x00},
	'k': {0x00, 0x7E, 0x10, 0x28, 0x44, 0x00, 0x00, 0x00},
	'l': {0x00, 0x00, 0x42, 0x7E, 0x40, 0x00, 0x00, 0x00},
	'm': {0x00, 0x7C, 0x04, 0x18, 0x04, 0x78, 0x00, 0x00},
	'n': {0x00, 0x7C, 0x08, 0x04, 0x04, 0x78, 0x00, 0x00},
	'o': {0x00, 0x38, 0x44, 0x44, 0x44, 0x38, 0x00, 0x00},
	'p': {0x00, 0xFC, 0x24, 0x24, 0x24, 0x18, 0x00, 0x00},
	'q': {0x00, 0x18, 0x24, 0x24, 0x24, 0xFC, 0x00, 0x00},
	'r': {0x00, 0x7C, 0x08, 0x04, 0x04, 0x08, 0x00, 0x00},
	's': {0x00, 0x48, 0x54, 0x54, 0x54, 0x20, 0x00, 0x00},
	't': {0x00, 0x04, 0x3E, 0x44, 0x40, 0x20, 0x00, 0x00},
	'u': {0x00, 0x3C, 0x40, 0x40, 0x20, 0x7C, 0x00, 0x00},
	'v': {0x00, 0x1C, 0x20, 0x40, 0x20, 0x1C, 0x00, 0x00},
	'w': {0x00, 0x3C, 0x40, 0x30, 0x40, 0x3C, 0x00, 0x00},
	'x': {0x00, 0x44, 0x28, 0x10, 0x28, 0x44, 0x00, 0x00},
	'y': {0x00, 0x1C, 0xA0, 0xA0, 0xA0, 0x7C, 0x00, 0x00},
	'z': {0x00, 0x44, 0x64, 0x54, 0x4C, 0x44, 0x00, 0x00},
	':': {0x00, 0x00, 0x36, 0x36, 0x00, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x40, 0x60, 0x00, 0x00, 0x00, 0x00},
	'-': {0x00, 0x08, 0x08, 0x08, 0x08, 0x08, 0x00, 0x00},
	'_': {0x00, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, 0x00},
	'/': {0x00, 0x60, 0x10, 0x08, 0x04, 0x02, 0x00, 0x00},
	'(': {0x00, 0x00, 0x1C, 0x22, 0x41, 0x00, 0x00, 0x00},
	')': {0x00, 0x00, 0x41, 0x22, 0x1C, 0x00, 0x00, 0x00},
	'%': {0x00, 0x62, 0x64, 0x08, 0x13, 0x23, 0x00, 0x00},
	'+': {0x00, 0x08, 0x08, 0x3E, 0x08, 0x08, 0x00, 0x00},
	'=': {0x00, 0x3E, 0x00, 0x00, 0x3E, 0x00, 0x00, 0x00},
}

type Font16x8 [16]byte

var font16x8 = map[byte]Font16x8{

	// ===== 空格 =====
	' ': {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},

	// ===== 数字 0~9 =====
	'0': {0xF0, 0xF8, 0x0C, 0x04, 0x04, 0x0C, 0xF8, 0xF0, 0x0F, 0x1F, 0x30, 0x20, 0x20, 0x30, 0x1F, 0x0F},
	'1': {0x00, 0x10, 0x18, 0xFC, 0xFC, 0x00, 0x00, 0x00, 0x00, 0x20, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x00},
	'2': {0x18, 0x1C, 0x04, 0x84, 0xC4, 0x7C, 0x38, 0x00, 0x30, 0x38, 0x2E, 0x27, 0x23, 0x21, 0x20, 0x00},
	'3': {0x18, 0x1C, 0x44, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x18, 0x38, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'4': {0x80, 0xE0, 0x70, 0x18, 0xFC, 0xFC, 0x00, 0x00, 0x07, 0x06, 0x06, 0x06, 0x3F, 0x3F, 0x06, 0x06},
	'5': {0xFC, 0xFC, 0x44, 0x44, 0x44, 0xC4, 0x84, 0x00, 0x18, 0x38, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'6': {0xF0, 0xF8, 0x4C, 0x44, 0x44, 0xCC, 0x88, 0x00, 0x0F, 0x1F, 0x22, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'7': {0x1C, 0x1C, 0x04, 0x84, 0xE4, 0x7C, 0x1C, 0x00, 0x00, 0x00, 0x3E, 0x3F, 0x01, 0x00, 0x00, 0x00},
	'8': {0xB8, 0xFC, 0x44, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x1F, 0x3F, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'9': {0x78, 0xFC, 0x84, 0x84, 0x84, 0xFC, 0xF8, 0x00, 0x00, 0x21, 0x33, 0x12, 0x1A, 0x0F, 0x07, 0x00},

	// ===== 大写 A~Z =====
	'A': {0x00, 0xC0, 0xF8, 0x3C, 0x3C, 0xF8, 0xC0, 0x00, 0x20, 0x3E, 0x07, 0x01, 0x01, 0x07, 0x3E, 0x20},
	'B': {0x04, 0xFC, 0xFC, 0x44, 0x44, 0xFC, 0xB8, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'C': {0xF0, 0xF8, 0x0C, 0x04, 0x04, 0x0C, 0x18, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x20, 0x30, 0x18, 0x00},
	'D': {0x04, 0xFC, 0xFC, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x30, 0x1F, 0x0F, 0x00},
	'E': {0x04, 0xFC, 0xFC, 0x44, 0xE4, 0x04, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x23, 0x20, 0x38, 0x00},
	'F': {0x04, 0xFC, 0xFC, 0x44, 0xE4, 0x04, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x03, 0x00, 0x00, 0x00},
	'G': {0xF0, 0xF8, 0x0C, 0x44, 0x44, 0xCC, 0x88, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x23, 0x3F, 0x1F, 0x00},
	'H': {0xFC, 0xFC, 0x40, 0x40, 0x40, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x02, 0x02, 0x02, 0x3F, 0x3F, 0x00},
	'I': {0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x00, 0x00, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x00, 0x00, 0x00},
	'J': {0x00, 0x80, 0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x18, 0x30, 0x20, 0x20, 0x1F, 0x0F, 0x00, 0x00},
	'K': {0x04, 0xFC, 0xFC, 0x40, 0xE0, 0xBC, 0x1C, 0x00, 0x20, 0x3F, 0x3F, 0x02, 0x07, 0x3D, 0x38, 0x00},
	'L': {0x04, 0xFC, 0xFC, 0x00, 0x00, 0x00, 0x00, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x20, 0x20, 0x30, 0x00},
	'M': {0xFC, 0xFC, 0x38, 0xE0, 0x38, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x00, 0x03, 0x00, 0x3F, 0x3F, 0x00},
	'N': {0xFC, 0xFC, 0x38, 0xE0, 0x00, 0xFC, 0xFC, 0x00, 0x3F, 0x3F, 0x00, 0x03, 0x0E, 0x3F, 0x3F, 0x00},
	'O': {0xF0, 0xF8, 0x0C, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x0F, 0x1F, 0x30, 0x20, 0x30, 0x1F, 0x0F, 0x00},
	'P': {0x04, 0xFC, 0xFC, 0x44, 0x44, 0x7C, 0x38, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x01, 0x01, 0x00, 0x00},
	'Q': {0xF0, 0xF8, 0x0C, 0x04, 0x0C, 0xF8, 0xF0, 0x00, 0x0F, 0x1F, 0x30, 0x38, 0x3C, 0x1F, 0x2F, 0x00},
	'R': {0x04, 0xFC, 0xFC, 0x44, 0xC4, 0x7C, 0x38, 0x00, 0x20, 0x3F, 0x3F, 0x20, 0x03, 0x3F, 0x3C, 0x00},
	'S': {0x38, 0x7C, 0x44, 0x44, 0x44, 0xC4, 0x80, 0x00, 0x18, 0x38, 0x20, 0x20, 0x23, 0x3F, 0x1F, 0x00},
	'T': {0x00, 0x04, 0xFC, 0xFC, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x3F, 0x3F, 0x00, 0x00, 0x00, 0x00},
	'U': {0xFC, 0xFC, 0x00, 0x00, 0x00, 0xFC, 0xFC, 0x00, 0x1F, 0x3F, 0x20, 0x20, 0x20, 0x3F, 0x1F, 0x00},
	'V': {0x1C, 0x7C, 0xE0, 0x80, 0xE0, 0x7C, 0x1C, 0x00, 0x00, 0x03, 0x0F, 0x38, 0x0F, 0x03, 0x00, 0x00},
	'W': {0xFC, 0x00, 0xC0, 0x30, 0xC0, 0x00, 0xFC, 0x00, 0x03, 0x1C, 0x03, 0x00, 0x03, 0x1C, 0x03, 0x00},
	'X': {0x0C, 0x3C, 0xF0, 0xC0, 0xF0, 0x3C, 0x0C, 0x00, 0x30, 0x3C, 0x0F, 0x03, 0x0F, 0x3C, 0x30, 0x00},
	'Y': {0x1C, 0x3C, 0xE0, 0x80, 0xE0, 0x3C, 0x1C, 0x00, 0x00, 0x00, 0x3F, 0x3F, 0x00, 0x00, 0x00, 0x00},
	'Z': {0x0C, 0x04, 0x84, 0xC4, 0x64, 0x3C, 0x1C, 0x00, 0x38, 0x30, 0x26, 0x23, 0x21, 0x20, 0x30, 0x00},

	// ===== 常用符号 =====
	':': {0x00, 0x00, 0x30, 0x30, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C, 0x00, 0x00, 0x00, 0x00},
	'.': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x30, 0x30, 0x00, 0x00, 0x00, 0x00, 0x00},
	'-': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04, 0x00},
	'_': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00},
	'/': {0x00, 0x60, 0x10, 0x08, 0x04, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
}

func (o *OLED128x32) ShowString16(line int, x int, s string) {
	// line 只能用 0 或 1
	// 因为 16 高会占两个 page：
	// line=0 -> page 0,1
	// line=1 -> page 2,3
	if line < 0 || line > 1 {
		return
	}

	topPage := line * 2
	bottomPage := topPage + 1

	for _, ch := range s {
		f, ok := font16x8[byte(ch)]
		if !ok {
			f = font16x8[' ']
		}

		// 上半部分 8 字节
		o.dev.Write([]byte{0x00, 0xB0 + byte(topPage)})
		o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
		o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

		top := append([]byte{0x40}, f[0:8]...)
		o.dev.Write(top)

		// 下半部分 8 字节
		o.dev.Write([]byte{0x00, 0xB0 + byte(bottomPage)})
		o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
		o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

		bottom := append([]byte{0x40}, f[8:16]...)
		o.dev.Write(bottom)

		// 每个字符宽度 8 像素
		x += 8
	}
}

type OLED128x32 struct {
	dev *i2c.Dev
}

func NewOLED128x32(bus i2c.Bus, addr uint16) *OLED128x32 {
	return &OLED128x32{
		dev: &i2c.Dev{Bus: bus, Addr: addr},
	}
}

func (o *OLED128x32) Init() error {
	cmds := []byte{
		0xAE,
		0x00, 0x10,
		0x40,
		0x81, 0x7F,
		0xA1, 0xA6,
		0xA8, 0x1F,
		0xC8,
		0xD3, 0x00,
		0xD5, 0x80,
		0xD9, 0xF1,
		0xDA, 0x02,
		0xDB, 0x40,
		0x8D, 0x14,
		0xAF,
	}

	for _, c := range cmds {
		_, err := o.dev.Write([]byte{0x00, c})
		if err != nil {
			return err
		}
	}
	return nil
}

func (o *OLED128x32) Clear() {
	for page := 0; page < 4; page++ {
		o.dev.Write([]byte{0x00, 0xB0 + byte(page)})
		o.dev.Write([]byte{0x00, 0x00})
		o.dev.Write([]byte{0x00, 0x10})

		buf := make([]byte, 129)
		buf[0] = 0x40
		o.dev.Write(buf)
	}
}

func (o *OLED128x32) ShowString(line int, x int, s string) {
	if line < 0 || line > 3 {
		return
	}

	o.dev.Write([]byte{0x00, 0xB0 + byte(line)})
	o.dev.Write([]byte{0x00, byte(0x00 | (x & 0x0F))})
	o.dev.Write([]byte{0x00, byte(0x10 | ((x >> 4) & 0x0F))})

	d := []byte{0x40}
	for _, ch := range s {
		f := font8x8[byte(ch)]
		d = append(d, f[:]...)
	}
	o.dev.Write(d)
}

// 带超时的I2C设备初始化检测（1秒超时）
func initI2CDeviceWithTimeout(name string, initFunc func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	errChan := make(chan error, 1)
	go func() {
		errChan <- initFunc()
	}()

	select {
	case err := <-errChan:
		return err
	case <-ctx.Done():
		return fmt.Errorf("初始化超时(1秒)")
	}
}

// ========================================================== 播放音频============================================
func playAudio(filePath string) {
	go func() {
		//cmd := exec.Command("tinyplay", filePath)
		cmd := exec.Command("tinyplay", filePath, "-v", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		err := cmd.Run()
		if err != nil {
			log.Printf("播放音频失败 %s: %v", filePath, err)
		}
		log.Printf("播放音频: %s", filePath)
	}()
}

func reconnectSignal(conn *signal.Connection) {
	reconnectMu.Lock()
	if reconnecting {
		reconnectMu.Unlock()
		return
	}
	reconnecting = true
	reconnectMu.Unlock()

	// 断网重连：一直重试直到连上，不再只试一次就停（与 SMB 2026-12-11 修复一致）。
	// 退避 2s -> 5s -> 10s -> 20s -> 30s（封顶）；每轮先等本地网络就绪。
	// 信令重连成功就必须清掉 disconnectHandled：它只在 ICE OnConnect 时清，
	// 若重连后没有网页端连进来（无 ICE），标志会一直挂着，下一次信令断开
	// 会被 OnDisconnect 当作"已处理"忽略，整机停在离线（2026-12-13 SMB 实测）。
	go func() {
		defer func() {
			reconnectMu.Lock()
			reconnecting = false
			reconnectMu.Unlock()
		}()

		delays := []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}
		for attempt := 1; ; attempt++ {
			idx := attempt - 1
			if idx >= len(delays) {
				idx = len(delays) - 1
			}
			time.Sleep(delays[idx])

			if !waitForNetwork(10 * time.Second) {
				log.Printf("RTC: reconnect attempt %d: network not ready, retry later", attempt)
				continue
			}

			log.Printf("RTC: reconnecting to signal server... (attempt %d)", attempt)
			err := conn.Connect()
			if err != nil {
				log.Printf("RTC: reconnect failed (attempt %d): %v", attempt, err)
				continue
			}

			disconnectHandled = false
			log.Printf("RTC: reconnected to signal server after %d attempt(s), waiting web app.", attempt)
			return
		}
	}()
}

func stopRTSPStream() {
	// The video transport is going away, so motion detection may resume.
	videoTransportActive.Store(false)
	videoStreamMu.Lock()
	defer videoStreamMu.Unlock()

	if videoStreamStop == nil {
		log.Println("VIDEO: stopRTSPStream called, but no video stream running.")
		return
	}

	log.Println("VIDEO: stopping RTSP stream...")

	close(videoStreamStop)
	videoStreamStop = nil
	videoStreamSource = ""

	log.Println("VIDEO: RTSP stream state cleared.")
}

// stopMIPICamera releases the VIN/ISP channel held by tinyvisionIpcV1 before
// another video source claims it. tdl_mipi stop kills the service with -9.
// Without it the driver keeps the channel half-initialised: the next re-open
// logs "[VIN_ERR]buffer count is invalid, set to 3", the capture process drops
// frames and RTSP clients get connection reset.
func stopMIPICamera() {
	log.Println("MIPI: stopping tdl_mipi")
	cmd := exec.Command("tdl_mipi", "stop")
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		// "service is already dead" exits 1 and is not a failure.
		log.Printf("MIPI: tdl_mipi stop: %v (%s)", err, msg)
	} else {
		log.Printf("MIPI: tdl_mipi stop: %s", msg)
	}

	mipiMu.Lock()
	mipiRunning = false
	mipiMu.Unlock()
	videoTransportActive.Store(false)

	// Let the VIN/ISP pipeline finish tearing down before anyone re-opens it.
	time.Sleep(2 * time.Second)
}

func startButtonMonitor() {
	go func() {
		log.Println("BUTTON: monitor started")

		leftPressed := false
		rightPressed := false

		// 左键上电时可能是低电平（按键悬空/按下），不能当成一次真实按下，
		// 否则一开机就起录音。这里按初始电平对齐状态，之后只认电平跳变。
		if leftButton != nil {
			leftPressed = leftButton.Read() == gpio.Low
			if leftPressed {
				log.Println("BUTTON: 左键初始为低电平，按已按下处理（等抬起后再计一次按下）")
			}
		}

		if rightButton != nil {
			mqttRightButtonActive.Store(rightButton.Read() == gpio.Low)
			mqttRightButtonKnown.Store(true)
			reportMQTTInputState()
		}

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()

		for range ticker.C {
			// 左键：GPIO1，按下接地，低电平有效。
			if leftButton != nil {
				level := leftButton.Read()

				if level == gpio.Low && !leftPressed {
					time.Sleep(30 * time.Millisecond)
					if leftButton.Read() == gpio.Low {
						leftPressed = true
						// Release Two: 左键 = 布防/撤防开关（frank 2026-12-13 定）。
						// 按一次布防，再按一次撤防，走与 MQTT set_motion 相同的路径，
						// OLED 第 4 行 ARM 与网页状态都由同一开关驱动。
						armed := !motionArmed.Load()
						log.Printf("LEFT button pushed, toggle arm -> %v", armed)
						applyMotionCommand(armed, 0)
					}
				}

				if level == gpio.High && leftPressed {
					leftPressed = false
					log.Println("LEFT button released")
				}
			}

			// 右键：GPIO3，按下接地，低电平有效。
			if rightButton != nil {
				level := rightButton.Read()

				if level == gpio.Low && !rightPressed {
					time.Sleep(30 * time.Millisecond)
					if rightButton.Read() == gpio.Low {
						rightPressed = true
						mqttRightButtonActive.Store(true)
						if err := PublishMQTTEvent("level_trigger", rightButtonMQTTState()); err != nil {
							log.Printf("BUTTON: 电平触发 MQTT unavailable: %v", err)
						} else {
							log.Println("BUTTON: 电平触发 MQTT event queued")
						}
						// Board-local clip (Dec 6 method): 10s, same as motion.
						if name, e := startClipRecording(10, "button"); e != nil {
							log.Printf("BUTTON: local clip failed: %v", e)
						} else {
							log.Printf("BUTTON: local clip started %s", name)
						}
						reportMQTTInputState()
					}
				}

				if level == gpio.High && (rightPressed || mqttRightButtonActive.Load()) {
					time.Sleep(30 * time.Millisecond)
					if rightButton.Read() == gpio.High {
						rightPressed = false
						mqttRightButtonActive.Store(false)
						reportMQTTInputState()
					}
				}
			}
		}
	}()
}
