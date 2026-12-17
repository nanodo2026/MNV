package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v3"
)

const (
	messageDisplayTime = 8 * time.Second
	wavSampleRate      = 16000
	wavMaxBytes        = 44 + 12*wavSampleRate*2
	wavChunkBytes      = 8192
)

// Protected by oledDisplayMu, together with the connection status rows.
var oledMessageRows [4]string
var oledMessageUntil time.Time
var oledMessageTimer *time.Timer

type customerWAVUpload struct {
	channel *webrtc.DataChannel
	id      string
	next    int
	timer   *time.Timer
	data    []byte
}

var customerWAVMu sync.Mutex
var customerWAV *customerWAVUpload
var customerPlaying atomic.Bool

func customerReply(dc *webrtc.DataChannel, id, status string) {
	sendJSONToPC(dc, map[string]interface{}{"type": "customer_status", "id": id, "status": status})
}

func handleCustomerMessage(message map[string]interface{}, dc *webrtc.DataChannel) {
	id, _ := message["id"].(string)
	if id == "" || len(id) > 40 {
		return
	}
	text, _ := message["text"].(string)
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 64 || strings.IndexFunc(text, func(r rune) bool { return r < 32 || r > 126 }) >= 0 {
		customerReply(dc, id, "invalid_text")
		return
	}
	var rows [4]string
	for i := 0; text != ""; i++ {
		width := len(text)
		if width > 16 {
			width = 16
		}
		rows[i], text = text[:width], text[width:]
	}
	oledDisplayMu.Lock()
	if oled == nil {
		oledDisplayMu.Unlock()
		customerReply(dc, id, "display_unavailable")
		return
	}
	oledMessageRows = rows
	oledMessageUntil = time.Now().Add(messageDisplayTime)
	if oledMessageTimer != nil {
		oledMessageTimer.Stop()
	}
	oledMessageTimer = time.AfterFunc(messageDisplayTime, showOLEDConnections)
	writeOLEDRowsLocked(rows)
	oledDisplayMu.Unlock()
	customerReply(dc, id, "displayed")
}

func clearCustomerWAV() {
	customerWAVMu.Lock()
	if customerWAV != nil {
		customerWAV.timer.Stop()
		customerWAV = nil
	}
	customerWAVMu.Unlock()
}

func handleCustomerWAV(message map[string]interface{}, dc *webrtc.DataChannel) {
	id, _ := message["id"].(string)
	if id == "" || len(id) > 40 {
		return
	}
	seq, seqOK := message["seq"].(float64)
	last, lastOK := message["last"].(bool)
	encoded, _ := message["wav"].(string)
	if !seqOK || seq < 0 || seq > wavMaxBytes/wavChunkBytes || seq != float64(int(seq)) || !lastOK || len(encoded) > base64.StdEncoding.EncodedLen(wavChunkBytes) {
		customerReply(dc, id, "invalid_audio")
		return
	}
	chunk, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(chunk) == 0 || len(chunk) > wavChunkBytes || (!last && len(chunk) != wavChunkBytes) {
		customerReply(dc, id, "invalid_audio")
		return
	}

	customerWAVMu.Lock()
	if seq == 0 {
		if customerPlaying.Load() || (customerWAV != nil && customerWAV.channel != dc) {
			customerWAVMu.Unlock()
			customerReply(dc, id, "audio_busy")
			return
		}
		if customerWAV != nil {
			customerWAV.timer.Stop()
		}
		upload := &customerWAVUpload{channel: dc, id: id}
		upload.timer = time.AfterFunc(10*time.Second, func() {
			customerWAVMu.Lock()
			if customerWAV == upload {
				customerWAV = nil
			}
			customerWAVMu.Unlock()
		})
		customerWAV = upload
	}
	if customerWAV == nil || customerWAV.channel != dc || customerWAV.id != id || customerWAV.next != int(seq) || len(customerWAV.data)+len(chunk) > wavMaxBytes {
		customerWAVMu.Unlock()
		customerReply(dc, id, "invalid_audio")
		return
	}
	customerWAV.data = append(customerWAV.data, chunk...)
	customerWAV.next++
	if !last {
		customerWAVMu.Unlock()
		return
	}
	wav := customerWAV.data
	customerWAV.timer.Stop()
	customerWAV = nil
	if !validCustomerWAV(wav) {
		customerWAVMu.Unlock()
		customerReply(dc, id, "invalid_audio")
		return
	}
	customerPlaying.Store(true)
	customerWAVMu.Unlock()
	go func() {
		err := playCustomerWAV(wav)
		customerPlaying.Store(false)
		if err != nil {
			log.Printf("Customer WAV playback failed: %v", err)
			customerReply(dc, id, "audio_failed")
			return
		}
		customerReply(dc, id, "played")
	}()
}

func validCustomerWAV(wav []byte) bool {
	if len(wav) <= 44 || len(wav) > wavMaxBytes || len(wav)%2 != 0 {
		return false
	}
	u16 := binary.LittleEndian.Uint16
	u32 := binary.LittleEndian.Uint32
	return string(wav[0:4]) == "RIFF" && u32(wav[4:8]) == uint32(len(wav)-8) &&
		string(wav[8:16]) == "WAVEfmt " && u32(wav[16:20]) == 16 &&
		u16(wav[20:22]) == 1 && u16(wav[22:24]) == 1 && u32(wav[24:28]) == wavSampleRate &&
		u32(wav[28:32]) == wavSampleRate*2 && u16(wav[32:34]) == 2 && u16(wav[34:36]) == 16 &&
		string(wav[36:40]) == "data" && u32(wav[40:44]) == uint32(len(wav)-44)
}

func playCustomerWAV(wav []byte) error {
	// tinyplay on this board is a shim that forwards the path to the resident
	// nanoaudio daemon, so the file has to exist at a real path. Passing
	// /proc/self/fd/3 used to work with tinyplay.real but the daemon resolves
	// the path in its own process and fails ("不是 wav"). Keep the full WAV
	// (header included) at a real path and delete it once playback returns.
	file, err := os.CreateTemp("/tmp", "nanodo-message-*.wav")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	if _, err := file.Write(wav); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/tinyplay", name, "-c", "1", "-r", "16000")
	return cmd.Run()
}
