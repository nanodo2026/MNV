package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v3"
)

const (
	nanodoDownloadRoot = "/mnt/UDISK/nanodo-downloads"
	nanodoFileChunk    = 32 * 1024
	nanodoFileWindow   = 8
)

type nanodoFileTransfer struct {
	id         string
	ready      chan struct{}
	ack        chan uint32
	complete   chan struct{}
	cancel     chan struct{}
	cancelOnce sync.Once
}

var nanodoFileTransferMu sync.Mutex
var activeNanodoFileTransfer *nanodoFileTransfer

func startNanodoFileDownload(message map[string]interface{}, dc *webrtc.DataChannel) {
	id, _ := message["transferId"].(string)
	filePath, _ := message["path"].(string)
	if !validNanodoTransferID(id) {
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "invalid_transfer_id"})
		return
	}
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "data_channel_not_open"})
		return
	}

	file, info, err := openNanodoDownloadFile(filePath)
	if err != nil {
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": err.Error()})
		return
	}

	transfer, ok := reserveNanodoFileTransfer(id, dc)
	if !ok {
		file.Close()
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "another_download_is_active"})
		return
	}

	go streamNanodoFileToPC(file, info.Name(), info.Size(), "nanodo_tf", transfer, dc)
}

func reserveNanodoFileTransfer(id string, dc *webrtc.DataChannel) (*nanodoFileTransfer, bool) {
	transfer := &nanodoFileTransfer{
		id: id, ready: make(chan struct{}, 1), ack: make(chan uint32, 1),
		complete: make(chan struct{}, 1), cancel: make(chan struct{}),
	}
	nanodoFileTransferMu.Lock()
	defer nanodoFileTransferMu.Unlock()
	if activeNanodoFileTransfer != nil || dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		return nil, false
	}
	activeNanodoFileTransfer = transfer
	return transfer, true
}

func clearNanodoFileTransfer(transfer *nanodoFileTransfer) {
	nanodoFileTransferMu.Lock()
	if activeNanodoFileTransfer == transfer {
		activeNanodoFileTransfer = nil
	}
	nanodoFileTransferMu.Unlock()
}

func validNanodoTransferID(id string) bool {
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

func openNanodoDownloadFile(requestedPath string) (*os.File, os.FileInfo, error) {
	if requestedPath == "" || !filepath.IsAbs(requestedPath) {
		return nil, nil, fmt.Errorf("path_must_be_absolute")
	}
	if err := ensureNanodoDownloadRoot(); err != nil {
		return nil, nil, err
	}
	root, err := filepath.EvalSymlinks(nanodoDownloadRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("download_folder_unavailable")
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(requestedPath))
	if err != nil {
		return nil, nil, fmt.Errorf("file_not_found")
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, nil, fmt.Errorf("file_must_be_inside_%s", nanodoDownloadRoot)
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("regular_file_required")
	}
	if info.Size() <= 0 {
		return nil, nil, fmt.Errorf("file_is_empty")
	}
	file, err := os.Open(resolved)
	if err != nil {
		return nil, nil, fmt.Errorf("file_open_failed")
	}
	return file, info, nil
}

func ensureNanodoDownloadRoot() error {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return fmt.Errorf("cannot_check_tf_card_mount")
	}
	mounted := false
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && strings.ReplaceAll(fields[1], "\\040", " ") == "/mnt/UDISK" {
			mounted = true
			break
		}
	}
	if !mounted {
		return fmt.Errorf("tf_card_not_mounted_at_/mnt/UDISK")
	}
	if err := os.MkdirAll(nanodoDownloadRoot, 0750); err != nil {
		return fmt.Errorf("download_folder_unavailable")
	}
	return nil
}

func handleNanodoFileDownloadControl(message map[string]interface{}) {
	id, _ := message["transferId"].(string)
	nanodoFileTransferMu.Lock()
	transfer := activeNanodoFileTransfer
	if transfer == nil || transfer.id != id {
		nanodoFileTransferMu.Unlock()
		return
	}

	switch message["cmd"] {
	case "file_download_ready":
		signalNanodoFileTransfer(transfer.ready)
	case "file_download_ack":
		value, ok := message["nextSeq"].(float64)
		if ok && value >= 0 && value <= float64(^uint32(0)) {
			select {
			case transfer.ack <- uint32(value):
			default:
			}
		}
	case "file_download_complete":
		signalNanodoFileTransfer(transfer.complete)
	case "file_download_cancel":
		transfer.cancelOnce.Do(func() { close(transfer.cancel) })
	}
	nanodoFileTransferMu.Unlock()
}

func signalNanodoFileTransfer(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func streamNanodoFileToPC(file io.ReadCloser, filename string, fileSize int64, source string, transfer *nanodoFileTransfer, dc *webrtc.DataChannel) {
	defer file.Close()
	defer clearNanodoFileTransfer(transfer)

	name := filepath.Base(filename)
	sendNanodoFileDownloadStatus(dc, "file_download_start", transfer.id, map[string]interface{}{
		"name": name, "size": fileSize, "chunkSize": nanodoFileChunk, "window": nanodoFileWindow, "source": source,
	})
	if err := awaitNanodoFileTransferSignal(dc, transfer, transfer.ready, 45*time.Second); err != nil {
		sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": err.Error()})
		return
	}

	remaining := fileSize
	var sequence uint32
	buffer := make([]byte, nanodoFileChunk)
	for remaining > 0 {
		select {
		case <-transfer.cancel:
			sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": "download_cancelled"})
			return
		default:
		}
		readSize := len(buffer)
		if int64(readSize) > remaining {
			readSize = int(remaining)
		}
		if _, err := io.ReadFull(file, buffer[:readSize]); err != nil {
			sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": "file_read_failed"})
			return
		}
		frame := make([]byte, 8+readSize)
		frame[0], frame[1], frame[2], frame[3] = 0xFD, 'N', 'D', '1'
		binary.BigEndian.PutUint32(frame[4:8], sequence)
		copy(frame[8:], buffer[:readSize])
		if err := sendWebRTCData(dc, frame); err != nil {
			sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": "data_channel_send_failed"})
			return
		}
		remaining -= int64(readSize)
		sequence++

		if sequence%nanodoFileWindow == 0 || remaining == 0 {
			if err := awaitNanodoFileDownloadAck(dc, transfer, sequence, 2*time.Minute); err != nil {
				sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": err.Error()})
				return
			}
		}
	}

	sendNanodoFileDownloadStatus(dc, "file_download_end", transfer.id, map[string]interface{}{"size": fileSize, "chunks": sequence})
	if err := awaitNanodoFileTransferSignal(dc, transfer, transfer.complete, 2*time.Minute); err != nil {
		sendNanodoFileDownloadStatus(dc, "file_download_error", transfer.id, map[string]interface{}{"error": err.Error()})
		return
	}
	sendNanodoFileDownloadStatus(dc, "file_download_done", transfer.id, map[string]interface{}{"size": fileSize})
}

func awaitNanodoFileDownloadAck(dc *webrtc.DataChannel, transfer *nanodoFileTransfer, expected uint32, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case next := <-transfer.ack:
			if next == expected {
				return nil
			}
			if next > expected {
				return fmt.Errorf("invalid_download_ack")
			}
		case <-transfer.cancel:
			return fmt.Errorf("download_cancelled")
		case <-timer.C:
			return fmt.Errorf("download_ack_timeout")
		case <-ticker.C:
			if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
				return fmt.Errorf("data_channel_closed")
			}
		}
	}
}

func awaitNanodoFileTransferSignal(dc *webrtc.DataChannel, transfer *nanodoFileTransfer, ch chan struct{}, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ch:
			return nil
		case <-transfer.cancel:
			return fmt.Errorf("download_cancelled")
		case <-timer.C:
			return fmt.Errorf("download_timeout")
		case <-ticker.C:
			if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
				return fmt.Errorf("data_channel_closed")
			}
		}
	}
}

func sendNanodoFileDownloadStatus(dc *webrtc.DataChannel, command, id string, fields map[string]interface{}) {
	if fields == nil {
		fields = map[string]interface{}{}
	}
	fields["cmd"] = command
	fields["transferId"] = id
	sendJSONToPC(dc, fields)
}
