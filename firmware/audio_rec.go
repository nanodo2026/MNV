package main

// 按键录音：板端“左键”按下开始录，松开立刻把 wav 经 WebRTC 数据通道发给 WebApp 播放。
//
// 设计要点：
//   1. 录音用板端 tinycap（card 0 / audiocodec，单声道 16k 16bit），录到 /tmp/nd_rec.wav。
//   2. 松开时给 tinycap 发 SIGINT 让它正常收尾；万一头部尺寸没写对，这里再自己修 RIFF/data 长度。
//   3. 传输分两步：先发 JSON 元数据（audio_rec_begin），再按 8KB 分块发二进制，最后发 audio_rec_end。
//      8KB 远小于 SCTP 单条消息上限，避免大文件一条 Send 卡住。
//   4. WebApp 侧也能主动触发（cmd=audio_rec, action=start/stop），方便不按实体键也能测。

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pion/webrtc/v3"
)

const (
	audioRecPath     = "/tmp/nd_rec.wav"
	audioSampleRate  = 16000
	audioChannels    = 1
	audioBits        = 16
	audioMaxSeconds  = 60
	audioChunkBytes  = 8192
	audioStopTimeout = 3 * time.Second

	// 录音增益：MIC1 gain volume（0–31，1 step = 1 dB）。按用户要求固定 20
	audioMicGain = 20
)

// audioPrepareMixer 打开录音通路。
// 板端历史实测配方（调试.txt）：MIC1 Switch=1、MIC1 gain volume=31、MIC1 Input Select=single，
// 再用 arecord -D hw:0,0 -f cd -t wav -r 44100 -c 1 能录到声音。这里用 amixer 的 numid 做等价设置。
//
//	numid=17 MIC1 Switch        开
//	numid=12 MIC1 gain volume   增益（用户指定 20）
//	numid=23 MIC1 Input Select  1 = single
//	numid=10 ADC1 volume        160
func audioPrepareMixer() {
	sets := [][]string{
		{"cset", "numid=17", "1"},
		{"cset", "numid=12", strconv.Itoa(audioMicGain)},
		{"cset", "numid=23", "1"},
		{"cset", "numid=10", "160"},
	}
	for _, args := range sets {
		cmd := exec.Command("amixer", append([]string{"-c", "0"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			log.Printf("AUDIO: amixer %v 失败: %v (%s)", args, err, strings.TrimSpace(string(out)))
		}
	}
	log.Printf("AUDIO: mixer 就绪 MIC1 gain=%d 采样率=%d", audioMicGain, audioSampleRate)
}

// audioChunkMagic 语音二进制块的 4 字节标识（"NDA1"），和 UART / 文件下载的魔数错开
var audioChunkMagic = [4]byte{'N', 'D', 'A', '1'}

var (
	audioRecMu     sync.Mutex
	audioRecCmd    *exec.Cmd
	audioRecActive bool
	audioRecSince  time.Time

	activeDCMu  sync.RWMutex
	activeDCRef *webrtc.DataChannel
)

// setActiveDC 记录当前打开的数据通道，实体按键触发录音时用它回传
func setActiveDC(dc *webrtc.DataChannel) {
	activeDCMu.Lock()
	activeDCRef = dc
	activeDCMu.Unlock()
}

func getActiveDC() *webrtc.DataChannel {
	activeDCMu.RLock()
	defer activeDCMu.RUnlock()
	return activeDCRef
}

// audioRecStart 开始录音。已在录则直接返回 false，避免按键抖动重复起进程
func audioRecStart(dc *webrtc.DataChannel) bool {
	audioRecMu.Lock()
	defer audioRecMu.Unlock()

	if audioRecActive {
		sendJSONToPC(dc, map[string]interface{}{
			"cmd":  "audio_rec_ack",
			"ok":   true,
			"note": "already recording",
		})
		return false
	}
	if dc == nil {
		dc = getActiveDC()
	}
	if dc == nil {
		log.Println("AUDIO: 无数据通道，忽略录音请求")
		return false
	}

	// 打开发音通路并设增益（MIC1 gain volume = 20）
	audioPrepareMixer()

	_ = os.Remove(audioRecPath)

	cmd := exec.Command("tinycap", audioRecPath,
		"-D", "0", "-d", "0",
		"-c", fmt.Sprintf("%d", audioChannels),
		"-r", fmt.Sprintf("%d", audioSampleRate),
		"-b", fmt.Sprintf("%d", audioBits),
		"-t", fmt.Sprintf("%d", audioMaxSeconds),
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logFile, err := os.OpenFile("/tmp/nd_rec.log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		log.Printf("AUDIO: tinycap 启动失败: %v", err)
		if logFile != nil {
			logFile.Close()
		}
		sendJSONToPC(dc, map[string]interface{}{
			"cmd":   "audio_rec_ack",
			"ok":    false,
			"error": "tinycap start failed: " + err.Error(),
		})
		return false
	}

	audioRecCmd = cmd
	audioRecActive = true
	audioRecSince = time.Now()
	log.Printf("AUDIO: 开始录音 pid=%d rate=%d ch=%d", cmd.Process.Pid, audioSampleRate, audioChannels)
	sendJSONToPC(dc, map[string]interface{}{
		"cmd":      "audio_rec_start",
		"rate":     audioSampleRate,
		"channels": audioChannels,
		"bits":     audioBits,
	})
	return true
}

// audioRecStop 停止录音，修好 wav 头，把文件分块发回 WebApp
func audioRecStop(dc *webrtc.DataChannel) {
	audioRecMu.Lock()
	cmd := audioRecCmd
	active := audioRecActive
	since := audioRecSince
	audioRecCmd = nil
	audioRecActive = false
	audioRecMu.Unlock()

	if !active || cmd == nil || cmd.Process == nil {
		if dc != nil {
			sendJSONToPC(dc, map[string]interface{}{
				"cmd":   "audio_rec_ack",
				"ok":    false,
				"error": "not recording",
			})
		}
		return
	}
	if dc == nil {
		dc = getActiveDC()
	}

	// SIGINT 让 tinycap 正常收尾（它会自己把 wav 头长度补对）
	_ = cmd.Process.Signal(syscall.SIGINT)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(audioStopTimeout):
		_ = cmd.Process.Signal(syscall.SIGKILL)
		<-done
		log.Println("AUDIO: tinycap 未在 3s 内退出，已强杀")
	}

	durationMs := time.Since(since).Milliseconds()

	if err := fixWAVHeader(audioRecPath); err != nil {
		log.Printf("AUDIO: wav 头修复失败: %v", err)
	}

	data, err := os.ReadFile(audioRecPath)
	if err != nil {
		log.Printf("AUDIO: 读取录音失败: %v", err)
		if dc != nil {
			sendJSONToPC(dc, map[string]interface{}{
				"cmd":   "audio_rec_ack",
				"ok":    false,
				"error": "read wav failed: " + err.Error(),
			})
		}
		return
	}

	peak := wavPeak(data)
	log.Printf("AUDIO: 录音结束 %d 字节 (%d ms) peak=%d", len(data), durationMs, peak)

	if dc == nil {
		log.Println("AUDIO: 录音结束但无数据通道，文件留在 " + audioRecPath)
		return
	}

	chunks := (len(data) + audioChunkBytes - 1) / audioChunkBytes
	sendJSONToPC(dc, map[string]interface{}{
		"cmd":        "audio_rec_begin",
		"size":       len(data),
		"chunks":     chunks,
		"chunkBytes": audioChunkBytes,
		"rate":       audioSampleRate,
		"channels":   audioChannels,
		"bits":       audioBits,
		"durationMs": durationMs,
		"peak":       peak,
	})

	for i := 0; i < chunks; i++ {
		start := i * audioChunkBytes
		end := start + audioChunkBytes
		if end > len(data) {
			end = len(data)
		}
		// 每块前面加 4 字节魔数 NDA1，页面据此把语音块和其它二进制流（UART/文件下载）分开
		payload := make([]byte, 4, 4+(end-start))
		copy(payload, audioChunkMagic[:])
		payload = append(payload, data[start:end]...)

		if err := sendWebRTCData(dc, payload); err != nil {
			log.Printf("AUDIO: 第 %d 块发送失败: %v", i, err)
			sendJSONToPC(dc, map[string]interface{}{
				"cmd":   "audio_rec_ack",
				"ok":    false,
				"error": fmt.Sprintf("chunk %d send failed: %v", i, err),
			})
			return
		}
		// 给 SCTP 一点缓冲时间，避免一口气灌满发送队列
		time.Sleep(2 * time.Millisecond)
	}

	sendJSONToPC(dc, map[string]interface{}{
		"cmd":  "audio_rec_end",
		"size": len(data),
	})
	log.Printf("AUDIO: 已发送 %d 块 / %d 字节", chunks, len(data))
}

// fixWAVHeader 按真实文件长度重算 RIFF 和 data 块长度（tinycap 被强杀时头部会是旧值）
func fixWAVHeader(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) < 44 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return fmt.Errorf("not a RIFF/WAVE file")
	}

	offset := 12
	dataOff, dataSize := -1, 0
	for offset+8 <= len(data) {
		chunkID := string(data[offset : offset+4])
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		if chunkID == "data" {
			dataOff = offset + 8
			dataSize = len(data) - dataOff
			break
		}
		offset += 8 + chunkSize
	}
	if dataOff < 0 {
		return fmt.Errorf("no data chunk")
	}

	binary.LittleEndian.PutUint32(data[4:8], uint32(len(data)-8))
	binary.LittleEndian.PutUint32(data[dataOff-4:dataOff], uint32(dataSize))
	return os.WriteFile(path, data, 0600)
}

// wavPeak 粗略看录音有没有声音（全 0 说明没接到麦克风）
func wavPeak(data []byte) int {
	if len(data) <= 44 {
		return 0
	}
	peak := 0
	for i := 44; i+1 < len(data); i += 2 {
		v := int(int16(binary.LittleEndian.Uint16(data[i : i+2])))
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	return peak
}

func audioRecStatusMap() map[string]interface{} {
	audioRecMu.Lock()
	defer audioRecMu.Unlock()
	return map[string]interface{}{
		"cmd":       "audio_rec_status",
		"recording": audioRecActive,
		"path":      audioRecPath,
		"rate":      audioSampleRate,
		"channels":  audioChannels,
		"bits":      audioBits,
	}
}

// handleAudioCommand 处理 WebApp 主动发来的录音指令
//
//	{"cmd":"audio_rec","action":"start"} / {"cmd":"audio_rec","action":"stop"}
//	{"cmd":"audio_rec_start"} / {"cmd":"audio_rec_stop"} / {"cmd":"audio_rec_status"}
func handleAudioCommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	cmd, _ := message["cmd"].(string)
	if cmd != "audio_rec" && cmd != "audio_rec_start" && cmd != "audio_rec_stop" && cmd != "audio_rec_status" {
		return false
	}
	if dc != nil {
		setActiveDC(dc)
	}

	action := cmd
	if cmd == "audio_rec" {
		action, _ = message["action"].(string)
		if action == "" {
			action = "status"
		}
	}

	switch action {
	case "start":
		audioRecStart(dc)
	case "stop":
		audioRecStop(dc)
	default:
		sendJSONToPC(dc, audioRecStatusMap())
	}
	return true
}

// marshalAudio 便于调试时打印元数据
func marshalAudio(obj interface{}) string {
	b, err := json.Marshal(obj)
	if err != nil {
		return ""
	}
	return string(b)
}
