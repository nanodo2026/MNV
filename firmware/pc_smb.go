package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hirochachacha/go-smb2"
	"github.com/pion/webrtc/v3"
)

const (
	pcSMBPort       = "445"
	pcSMBMaxEntries = 200
)

type pcSMBConnection struct {
	conn      net.Conn
	session   *smb2.Session
	share     *smb2.Share
	host      string
	shareName string
	rootPath  string
	busy      bool
}

var (
	pcSMBMu   sync.Mutex
	pcSMBOpMu sync.Mutex
	pcSMB     *pcSMBConnection
)

type pcSMBEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	IsDir   bool   `json:"isDir"`
	IsLink  bool   `json:"isLink"`
	ModTime string `json:"modTime"`
}

func handlePCSMBCommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	switch message["cmd"] {
	case "pc_smb_connect":
		go connectPCSMB(message, dc)
	case "pc_smb_disconnect":
		go disconnectPCSMB(dc)
	case "pc_smb_list":
		go listPCSMBDirectory(message, dc)
	case "pc_smb_download":
		go startPCSMBDownload(message, dc)
	default:
		return false
	}
	return true
}

func connectPCSMB(message map[string]interface{}, dc *webrtc.DataChannel) {
	host, _ := message["host"].(string)
	shareName, _ := message["share"].(string)
	requestedRoot, _ := message["rootPath"].(string)
	username, _ := message["username"].(string)
	password, _ := message["password"].(string)
	domain, _ := message["domain"].(string)
	host = strings.TrimSpace(host)
	shareName = strings.TrimSpace(shareName)
	username = strings.TrimSpace(username)
	domain = strings.TrimSpace(domain)
	rootPath, rootErr := cleanPCSMBPath(requestedRoot)
	if !validPCSMBHost(host) || !validPCSMBShareName(shareName) || rootErr != nil || username == "" || password == "" || len(username) > 128 || len(password) > 256 || len(domain) > 128 {
		sendPCSMBError(dc, "pc_smb_connect", "invalid_settings")
		return
	}

	pcSMBOpMu.Lock()
	defer pcSMBOpMu.Unlock()
	pcSMBMu.Lock()
	if pcSMB != nil && pcSMB.busy {
		pcSMBMu.Unlock()
		sendPCSMBError(dc, "pc_smb_connect", "download_in_progress")
		return
	}
	old := pcSMB
	pcSMB = nil
	pcSMBMu.Unlock()
	closePCSMBConnection(old)

	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, pcSMBPort), 5*time.Second)
	if err != nil {
		sendPCSMBError(dc, "pc_smb_connect", "pc_unreachable_or_smb_blocked")
		return
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	dialer := &smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: username, Password: password, Domain: domain}}
	session, err := dialer.Dial(conn)
	if err != nil {
		_ = conn.Close()
		sendPCSMBError(dc, "pc_smb_connect", "smb_authentication_or_negotiation_failed")
		return
	}
	share, err := session.Mount(shareName)
	if err != nil {
		_ = session.Logoff()
		_ = conn.Close()
		sendPCSMBError(dc, "pc_smb_connect", "share_unavailable_or_access_denied")
		return
	}
	rootInfo, err := share.Stat(rootPath)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		_ = share.Umount()
		_ = session.Logoff()
		_ = conn.Close()
		sendPCSMBError(dc, "pc_smb_connect", "test_folder_unavailable_or_not_a_directory")
		return
	}
	_ = conn.SetDeadline(time.Time{})
	pcSMBMu.Lock()
	pcSMB = &pcSMBConnection{conn: conn, session: session, share: share, host: host, shareName: shareName, rootPath: rootPath}
	pcSMBMu.Unlock()
	sendJSONToPC(dc, map[string]interface{}{"cmd": "pc_smb_connected", "host": host, "share": shareName, "rootPath": rootPath})
}

func disconnectPCSMB(dc *webrtc.DataChannel) {
	pcSMBOpMu.Lock()
	defer pcSMBOpMu.Unlock()
	pcSMBMu.Lock()
	current := pcSMB
	if current != nil && current.busy {
		pcSMBMu.Unlock()
		sendPCSMBError(dc, "pc_smb_disconnect", "download_in_progress")
		return
	}
	pcSMB = nil
	pcSMBMu.Unlock()
	closePCSMBConnection(current)
	sendJSONToPC(dc, map[string]interface{}{"cmd": "pc_smb_disconnected"})
}

func closePCSMBOnWebRTCDisconnect() {
	pcSMBOpMu.Lock()
	pcSMBMu.Lock()
	current := pcSMB
	pcSMB = nil
	pcSMBMu.Unlock()
	pcSMBOpMu.Unlock()
	if current != nil {
		// Closing the TCP socket also interrupts an SMB read in progress.
		_ = current.conn.Close()
	}
}

func closePCSMBConnection(current *pcSMBConnection) {
	if current == nil {
		return
	}
	_ = current.share.Umount()
	_ = current.session.Logoff()
	_ = current.conn.Close()
}

func listPCSMBDirectory(message map[string]interface{}, dc *webrtc.DataChannel) {
	requested, _ := message["path"].(string)
	cleanPath, err := cleanPCSMBPath(requested)
	if err != nil {
		sendPCSMBError(dc, "pc_smb_list", "invalid_path")
		return
	}
	pcSMBOpMu.Lock()
	defer pcSMBOpMu.Unlock()
	pcSMBMu.Lock()
	current := pcSMB
	if current == nil {
		pcSMBMu.Unlock()
		sendPCSMBError(dc, "pc_smb_list", "not_connected")
		return
	}
	if current.busy {
		pcSMBMu.Unlock()
		sendPCSMBError(dc, "pc_smb_list", "download_in_progress")
		return
	}
	share := current.share
	rootPath := current.rootPath
	pcSMBMu.Unlock()

	sharePath, err := joinPCSMBRoot(rootPath, cleanPath)
	if err != nil {
		sendPCSMBError(dc, "pc_smb_list", "path_outside_test_folder")
		return
	}
	entries, err := readPCSMBDirectory(share, sharePath)
	if err != nil {
		sendPCSMBError(dc, "pc_smb_list", "directory_unavailable")
		return
	}
	sendJSONToPC(dc, map[string]interface{}{"cmd": "pc_smb_directory", "path": cleanPath, "entries": entries.Items, "truncated": entries.Truncated})
}

type pcSMBDirectory struct {
	Items     []pcSMBEntry
	Truncated bool
}

func readPCSMBDirectory(share *smb2.Share, dir string) (pcSMBDirectory, error) {
	f, err := share.Open(dir)
	if err != nil {
		return pcSMBDirectory{}, err
	}
	defer f.Close()
	infos, err := f.Readdir(pcSMBMaxEntries + 1)
	if err != nil && err != io.EOF {
		return pcSMBDirectory{}, err
	}
	truncated := len(infos) > pcSMBMaxEntries
	if truncated {
		infos = infos[:pcSMBMaxEntries]
	}
	items := make([]pcSMBEntry, 0, len(infos))
	for _, info := range infos {
		items = append(items, pcSMBEntry{
			Name: info.Name(), Size: info.Size(), IsDir: info.IsDir(),
			IsLink: info.Mode()&os.ModeSymlink != 0, ModTime: info.ModTime().UTC().Format(time.RFC3339),
		})
	}
	return pcSMBDirectory{Items: items, Truncated: truncated}, nil
}

func startPCSMBDownload(message map[string]interface{}, dc *webrtc.DataChannel) {
	id, _ := message["transferId"].(string)
	requested, _ := message["path"].(string)
	cleanPath, err := cleanPCSMBPath(requested)
	if !validNanodoTransferID(id) || err != nil {
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "invalid_smb_path_or_transfer_id"})
		return
	}
	if dc == nil || dc.ReadyState() != webrtc.DataChannelStateOpen {
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "data_channel_not_open"})
		return
	}
	transfer, ok := reserveNanodoFileTransfer(id, dc)
	if !ok {
		return
	}

	pcSMBOpMu.Lock()
	pcSMBMu.Lock()
	current := pcSMB
	if current == nil || current.busy {
		pcSMBMu.Unlock()
		pcSMBOpMu.Unlock()
		clearNanodoFileTransfer(transfer)
		reason := "not_connected"
		if current != nil {
			reason = "another_smb_operation_active"
		}
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": reason})
		return
	}
	sharePath, err := joinPCSMBRoot(current.rootPath, cleanPath)
	if err != nil {
		pcSMBMu.Unlock()
		pcSMBOpMu.Unlock()
		clearNanodoFileTransfer(transfer)
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "path_outside_test_folder"})
		return
	}
	current.busy = true
	share := current.share
	pcSMBMu.Unlock()
	f, err := share.Open(sharePath)
	if err != nil {
		pcSMBMu.Lock()
		current.busy = false
		pcSMBMu.Unlock()
		pcSMBOpMu.Unlock()
		clearNanodoFileTransfer(transfer)
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "smb_file_open_failed"})
		return
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 {
		_ = f.Close()
		pcSMBMu.Lock()
		current.busy = false
		pcSMBMu.Unlock()
		pcSMBOpMu.Unlock()
		clearNanodoFileTransfer(transfer)
		sendNanodoFileDownloadStatus(dc, "file_download_error", id, map[string]interface{}{"error": "regular_nonempty_file_required"})
		return
	}
	pcSMBOpMu.Unlock()
	go func() {
		defer func() {
			pcSMBMu.Lock()
			current.busy = false
			pcSMBMu.Unlock()
		}()
		streamNanodoFileToPC(f, info.Name(), info.Size(), "pc_smb", transfer, dc)
	}()
}

func validPCSMBHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.To4() != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func validPCSMBShareName(name string) bool {
	if name == "" || len(name) > 80 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune(" _-$", r)) {
			return false
		}
	}
	return true
}

func cleanPCSMBPath(value string) (string, error) {
	value = strings.TrimSpace(strings.ReplaceAll(value, `\`, "/"))
	if len(value) > 512 || strings.HasPrefix(value, "/") || strings.Contains(value, ":") {
		return "", fmt.Errorf("invalid path")
	}
	if value == "" || value == "." {
		return ".", nil
	}
	clean := path.Clean(value)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes share")
	}
	return strings.ReplaceAll(clean, "/", `\`), nil
}

func joinPCSMBRoot(root, requested string) (string, error) {
	cleanRoot, err := cleanPCSMBPath(root)
	if err != nil {
		return "", err
	}
	cleanRequested, err := cleanPCSMBPath(requested)
	if err != nil {
		return "", err
	}
	if cleanRequested == "." {
		return cleanRoot, nil
	}
	if cleanRoot == "." {
		return cleanRequested, nil
	}
	return cleanRoot + `\` + cleanRequested, nil
}

func sendPCSMBError(dc *webrtc.DataChannel, request, reason string) {
	sendJSONToPC(dc, map[string]interface{}{"cmd": "pc_smb_error", "request": request, "error": reason})
}
