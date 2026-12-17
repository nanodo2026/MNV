package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pion/webrtc/v3"
)

//go:embed ota_apply.py
var otaHelper embed.FS

const (
	otaRoot       = "/mnt/UDISK/nanodo-updates"
	otaMaxPackage = 128 * 1024 * 1024
	otaChunkSize  = 32 * 1024
)

type otaUpload struct {
	id       string
	name     string
	size     int64
	expected string
	seq      uint32
	file     *os.File
	updated  time.Time
}

var otaMu sync.Mutex
var otaActive *otaUpload

func sendOTAStatus(dc *webrtc.DataChannel, cmd string, fields map[string]interface{}) {
	if fields == nil {
		fields = make(map[string]interface{})
	}
	fields["cmd"] = cmd
	sendJSONToPC(dc, fields)
}

func validOTAID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-') {
			return false
		}
	}
	return true
}

func isOTATFMounted() bool {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == "/mnt/UDISK" {
			return true
		}
	}
	return false
}

func otaStatus(dc *webrtc.DataChannel) {
	data, err := runOTAHelper("status")
	if err != nil {
		sendOTAStatus(dc, "ota_update_status", map[string]interface{}{"state": "error", "error": err.Error()})
		return
	}
	var status map[string]interface{}
	if json.Unmarshal(data, &status) != nil {
		status = map[string]interface{}{"state": "none"}
	}
	status["cmd"] = "ota_update_status"
	sendJSONToPC(dc, status)
}

func otaUpdateNeedsConfirmation() bool {
	data, err := runOTAHelper("status")
	if err != nil {
		return true
	}
	var status map[string]interface{}
	if json.Unmarshal(data, &status) != nil {
		return true
	}
	state, _ := status["state"].(string)
	return state == "applying" || state == "pending_confirmation"
}

func markFirmwareUpdateHealthy() {
	statePath := filepath.Join(otaRoot, "state.json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		return
	}
	var state map[string]interface{}
	if json.Unmarshal(data, &state) != nil || state["state"] != "applying" {
		return
	}
	id, _ := state["id"].(string)
	if id == "" {
		return
	}
	health := map[string]string{"id": id, "state": "healthy"}
	value, err := json.Marshal(health)
	if err != nil {
		return
	}
	temp := filepath.Join(otaRoot, "health.json.new")
	if os.WriteFile(temp, value, 0600) == nil {
		_ = os.Rename(temp, filepath.Join(otaRoot, "health.json"))
	}
}

func ensureOTAHelper() (string, error) {
	if err := os.MkdirAll(otaRoot, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(otaRoot, "apply.py")
	data, err := otaHelper.ReadFile("ota_apply.py")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, data, 0700); err != nil {
		return "", err
	}
	return path, nil
}

func runOTAHelper(args ...string) ([]byte, error) {
	path, err := ensureOTAHelper()
	if err != nil {
		return nil, err
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		return nil, fmt.Errorf("python3_unavailable")
	}
	commandArgs := append([]string{path}, args...)
	return exec.Command(python, commandArgs...).CombinedOutput()
}

func startOTAHelper(args ...string) error {
	path, err := ensureOTAHelper()
	if err != nil {
		return err
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		return fmt.Errorf("python3_unavailable")
	}
	logFile, err := os.OpenFile("/tmp/nanodo-ota.log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	commandArgs := append([]string{path}, args...)
	cmd := exec.Command(python, commandArgs...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return err
	}
	if err := cmd.Process.Release(); err != nil {
		logFile.Close()
		return err
	}
	_ = logFile.Close()
	return nil
}

func handleOTACommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	cmd, _ := message["cmd"].(string)
	switch cmd {
	case "ota_status":
		otaStatus(dc)
		return true
	case "ota_upload_begin":
		id, _ := message["transferId"].(string)
		name, _ := message["name"].(string)
		hash, _ := message["sha256"].(string)
		size, _ := message["size"].(float64)
		if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen || !isOTATFMounted() || !validOTAID(id) || name != "update.ndu" || size <= 0 || size > otaMaxPackage || len(hash) != 64 {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "invalid_upload_request"})
			return true
		}
		if _, err := hex.DecodeString(hash); err != nil {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "invalid_sha256"})
			return true
		}
		otaMu.Lock()
		defer otaMu.Unlock()
		if otaUpdateNeedsConfirmation() {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "finish_or_roll_back_current_update_first"})
			return true
		}
		if otaActive != nil && time.Since(otaActive.updated) > 5*time.Minute {
			_ = otaActive.file.Close()
			_ = os.Remove(filepath.Join(otaRoot, "upload.part"))
			otaActive = nil
		}
		if otaActive != nil {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "upload_already_active"})
			return true
		}
		if err := os.MkdirAll(otaRoot, 0700); err != nil {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "tf_card_write_failed"})
			return true
		}
		path := filepath.Join(otaRoot, "upload.part")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "tf_card_write_failed"})
			return true
		}
		otaActive = &otaUpload{id: id, name: name, size: int64(size), expected: strings.ToLower(hash), file: f, updated: time.Now()}
		sendOTAStatus(dc, "ota_upload_ready", map[string]interface{}{"transferId": id, "chunkSize": otaChunkSize, "nextSeq": 0})
		return true
	case "ota_upload_cancel":
		otaMu.Lock()
		defer otaMu.Unlock()
		if otaActive != nil && otaActive.id == message["transferId"] {
			otaActive.file.Close()
			os.Remove(filepath.Join(otaRoot, "upload.part"))
			otaActive = nil
		}
		sendOTAStatus(dc, "ota_update_status", map[string]interface{}{"state": "upload_cancelled"})
		return true
	case "ota_upload_finish":
		id, _ := message["transferId"].(string)
		otaMu.Lock()
		if otaActive == nil || otaActive.id != id {
			otaMu.Unlock()
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "no_matching_upload"})
			return true
		}
		u := otaActive
		if err := u.file.Sync(); err != nil {
			u.file.Close()
			otaActive = nil
			otaMu.Unlock()
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "tf_card_sync_failed"})
			return true
		}
		if err := u.file.Close(); err != nil {
			otaActive = nil
			otaMu.Unlock()
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "tf_card_close_failed"})
			return true
		}
		otaActive = nil
		otaMu.Unlock()
		path := filepath.Join(otaRoot, "upload.part")
		f, err := os.Open(path)
		if err == nil {
			h := sha256.New()
			_, err = io.Copy(h, f)
			if err == nil && hex.EncodeToString(h.Sum(nil)) != u.expected {
				err = fmt.Errorf("package_hash_mismatch")
			}
			f.Close()
		}
		if err != nil {
			os.Remove(path)
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": err.Error()})
			return true
		}
		pending := filepath.Join(otaRoot, "pending.ndu")
		if err = os.Rename(path, pending); err != nil {
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": "tf_card_rename_failed"})
			return true
		}
		_ = os.Remove(filepath.Join(otaRoot, "staged.json"))
		validation, validationErr := runOTAHelper("validate", pending)
		if validationErr != nil {
			os.Remove(pending)
			sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": id, "error": strings.TrimSpace(string(validation))})
			return true
		}
		var details map[string]interface{}
		_ = json.Unmarshal(validation, &details)
		details["cmd"] = "ota_upload_complete"
		details["transferId"] = id
		sendJSONToPC(dc, details)
		otaStatus(dc)
		return true
	case "ota_apply", "ota_commit", "ota_rollback":
		id, _ := message["updateId"].(string)
		if cmd == "ota_apply" {
			if err := startOTAHelper("apply", filepath.Join(otaRoot, "pending.ndu")); err != nil {
				sendOTAStatus(dc, "ota_update_status", map[string]interface{}{"state": "error", "error": err.Error()})
			} else {
				sendOTAStatus(dc, "ota_update_status", map[string]interface{}{"state": "applying"})
			}
		} else {
			operation := strings.TrimPrefix(cmd, "ota_")
			output, err := runOTAHelper(operation, id)
			if err != nil {
				sendOTAStatus(dc, "ota_update_status", map[string]interface{}{"state": "error", "error": strings.TrimSpace(string(output))})
			} else {
				otaStatus(dc)
			}
		}
		return true
	}
	return false
}

func receiveOTAChunk(frame []byte, dc *webrtc.DataChannel) bool {
	if len(frame) < 9 || frame[0] != 0xFE || frame[1] != 'N' || frame[2] != 'U' || frame[3] != '1' {
		return false
	}
	seq := uint32(frame[4])<<24 | uint32(frame[5])<<16 | uint32(frame[6])<<8 | uint32(frame[7])
	otaMu.Lock()
	defer otaMu.Unlock()
	u := otaActive
	if u == nil {
		sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"error": "no_active_upload"})
		return true
	}
	if seq != u.seq {
		sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": u.id, "error": "chunk_sequence_error", "nextSeq": u.seq})
		return true
	}
	payload := frame[8:]
	if len(payload) == 0 || len(payload) > otaChunkSize || int64(len(payload))+int64(u.seq)*otaChunkSize > u.size {
		sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": u.id, "error": "invalid_chunk"})
		return true
	}
	if _, err := u.file.Write(payload); err != nil {
		sendOTAStatus(dc, "ota_upload_error", map[string]interface{}{"transferId": u.id, "error": "tf_card_write_failed"})
		return true
	}
	u.seq++
	u.updated = time.Now()
	sendOTAStatus(dc, "ota_upload_ack", map[string]interface{}{"transferId": u.id, "nextSeq": u.seq, "received": int64(u.seq-1)*otaChunkSize + int64(len(payload)), "size": u.size})
	return true
}
