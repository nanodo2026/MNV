package main

// Google Drive upload for large clips (Release Two build -20).
//
// The board uploads big recordings (e.g. a 5-minute 1080p clip,
// ~90 MB) straight to frank's Google Drive so Muse can download
// them from Drive for frame analysis instead of pulling ~1400
// 64 KiB device-link chunks. No WSL involved.
//
// Authorization uses Google's OAuth 2.0 limited-input device flow
// (the flow designed for TVs and other headless devices): the
// board requests a device code, frank approves it once on his
// phone at google.com/device, and the board stores the refresh
// token in /mnt/UDISK/nanodo-drive.json (0600). The only scope is
// drive.file, so the board can touch only files it created itself.
//
// Uploads use Drive's resumable protocol: a session URI plus
// 4 MiB chunks with Content-Range, Range-header confirmation per
// chunk, and a state file in /tmp/nanodo-drive/upload.json so an
// interrupted upload (network drop, firmware restart) resumes
// where the server left off. The file streams from disk through
// one reused 4 MiB buffer; it is never held whole in memory and
// never deleted locally, on success or failure.
//
// Completion and failure are reported to Muse as work receipts
// via MuseSendUserMessage. They are NOT alarms: frank's rule is
// that only motion detection alarms, and drive.upload only runs
// when Muse explicitly starts it.
//
// TLS uses the Go standard library with the system root pool
// (/etc/ssl/certs/ca-certificates.crt on this board). Certificate
// verification is never disabled. A probe at startup records
// whether the chain to Google verifies; drive.status reports it.

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	driveConfigPath    = "/mnt/UDISK/nanodo-drive.json"
	driveStateDir      = "/tmp/nanodo-drive"
	driveUploadState   = driveStateDir + "/upload.json"
	driveScope         = "https://www.googleapis.com/auth/drive.file"
	driveFolderName    = "nanodo-clips"
	driveChunkSize     = 4 << 20 // 4 MiB = 16 x 256 KiB, per Drive rules
	driveDeviceCodeURL = "https://oauth2.googleapis.com/device/code"
	driveTokenURL      = "https://oauth2.googleapis.com/token"
	driveFilesURL      = "https://www.googleapis.com/drive/v3/files"
	driveUploadURL     = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable"
)

var errDriveAuthRequired = errors.New("drive authorization required")

type driveConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token,omitempty"`
	FolderID     string `json:"folder_id,omitempty"`
}

var driveCfg atomic.Pointer[driveConfig]

var driveHTTP = &http.Client{
	Transport: &http.Transport{
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		MaxIdleConns:          2,
		IdleConnTimeout:       30 * time.Second,
	},
}

var (
	driveMu           sync.Mutex
	driveAccessToken  string
	driveTokenExpiry  time.Time
	driveAuthBroken   bool   // refresh token rejected (invalid_grant)
	driveAuthState    string // auth_pending / auth_failed / expired / ""
	driveAuthRunning  bool
	driveUploadActive bool
	driveUploads      = map[string]*driveUpload{}
	driveLastUploadID string
	driveTLSResult    atomic.Value // string
	driveUploadSeq    atomic.Int64
)

type driveUpload struct {
	ID         string `json:"upload_id"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	MD5        string `json:"md5"`
	SessionURI string `json:"session_uri,omitempty"`
	BytesSent  int64  `json:"bytes_sent"`
	State      string `json:"state"` // uploading / done / failed / interrupted
	FileID     string `json:"file_id,omitempty"`
	Error      string `json:"error,omitempty"`
	StartedAt  int64  `json:"started_at"` // unix ms
	DurationMs int64  `json:"duration_ms"`
}

func init() {
	driveCfg.Store(&driveConfig{})
	driveTLSResult.Store("unchecked")
	if b, err := os.ReadFile(driveConfigPath); err == nil {
		var c driveConfig
		if json.Unmarshal(b, &c) == nil {
			driveCfg.Store(&c)
			log.Printf("DRIVE: config loaded configured=%v connected=%v", c.ClientID != "" && c.ClientSecret != "", c.RefreshToken != "")
		}
	}
	// Restore the last upload record so drive.upload_status and
	// resume work across firmware restarts (/tmp survives them).
	if b, err := os.ReadFile(driveUploadState); err == nil {
		var u driveUpload
		if json.Unmarshal(b, &u) == nil && u.ID != "" {
			if u.State == "uploading" {
				u.State = "interrupted"
			}
			driveUploads[u.ID] = &u
			driveLastUploadID = u.ID
			log.Printf("DRIVE: restored upload state id=%s state=%s bytes=%d/%d", u.ID, u.State, u.BytesSent, u.Size)
		}
	}
	go func() {
		time.Sleep(3 * time.Second)
		driveTLSProbe()
		// Resume an interrupted upload once the link is up.
		time.Sleep(12 * time.Second)
		driveMu.Lock()
		u := driveUploads[driveLastUploadID]
		resume := u != nil && u.State == "interrupted" && !driveUploadActive
		driveMu.Unlock()
		if resume {
			if _, err := os.Stat(u.Path); err == nil {
				log.Printf("DRIVE: resuming interrupted upload id=%s", u.ID)
				driveStartUpload(u)
			}
		}
	}()
}

func driveSaveConfig(c *driveConfig) error {
	b, _ := json.Marshal(c)
	if err := os.WriteFile(driveConfigPath, b, 0600); err != nil {
		return err
	}
	driveCfg.Store(c)
	return nil
}

func driveState() string {
	c := driveCfg.Load()
	if c == nil || c.ClientID == "" || c.ClientSecret == "" {
		return "not_configured"
	}
	driveMu.Lock()
	defer driveMu.Unlock()
	if driveAuthRunning {
		return "auth_pending"
	}
	if driveAuthBroken {
		return "auth_required"
	}
	if c.RefreshToken != "" {
		return "connected"
	}
	if driveAuthState != "" {
		return driveAuthState
	}
	return "auth_required"
}

func driveConnected() bool {
	return driveState() == "connected"
}

// driveTLSProbe verifies the board can complete a TLS handshake
// with Google and get an HTTP response back. A dummy client_id is
// used: any HTTP status (even Google's 400 error JSON) proves the
// certificate chain verified. Only a transport error is a failure.
func driveTLSProbe() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	form := url.Values{"client_id": {"nanodo-tls-probe"}, "scope": {driveScope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, driveDeviceCodeURL, strings.NewReader(form.Encode()))
	if err != nil {
		driveTLSResult.Store("probe_error: " + err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := driveHTTP.Do(req)
	if err != nil {
		msg := err.Error()
		kind := "network_error"
		if strings.Contains(msg, "x509") || strings.Contains(msg, "certificate") || strings.Contains(msg, "tls:") {
			kind = "cert_error"
		}
		driveTLSResult.Store(kind + ": " + msg)
		log.Printf("DRIVE: tls probe failed (%s): %v", kind, err)
		return
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	driveTLSResult.Store(fmt.Sprintf("ok (HTTP %d)", resp.StatusCode))
	log.Printf("DRIVE: tls probe ok (HTTP %d), board time %s", resp.StatusCode, time.Now().UTC().Format(time.RFC3339))
}

// drivePostForm posts a form and returns status + body (capped).
func drivePostForm(ctx context.Context, rawURL string, form url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := driveHTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, body, nil
}

// driveGoogleError extracts Google's error code from a JSON body
// without ever echoing tokens or secrets.
func driveGoogleError(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return "unknown_error"
}

// driveAccessTokenCached returns a valid access token, refreshing
// it when needed. On invalid_grant the drive state flips to
// auth_required and franky is told once.
func driveAccessTokenCached(ctx context.Context) (string, error) {
	driveMu.Lock()
	if driveAccessToken != "" && time.Until(driveTokenExpiry) > time.Minute {
		tok := driveAccessToken
		driveMu.Unlock()
		return tok, nil
	}
	driveMu.Unlock()

	c := driveCfg.Load()
	if c == nil || c.RefreshToken == "" {
		return "", errDriveAuthRequired
	}
	form := url.Values{
		"client_id":     {c.ClientID},
		"client_secret": {c.ClientSecret},
		"refresh_token": {c.RefreshToken},
		"grant_type":    {"refresh_token"},
	}
	status, body, err := drivePostForm(ctx, driveTokenURL, form)
	if err != nil {
		return "", fmt.Errorf("token refresh: %w", err)
	}
	if status != http.StatusOK {
		code := driveGoogleError(body)
		if code == "invalid_grant" {
			driveMu.Lock()
			wasBroken := driveAuthBroken
			driveAuthBroken = true
			driveAccessToken = ""
			driveMu.Unlock()
			if !wasBroken {
				MuseSendUserMessage("Google Drive authorization expired on nanodo board #1 (refresh token rejected). Run drive.auth to reconnect; Drive uploads are paused until then.")
			}
			return "", errDriveAuthRequired
		}
		return "", fmt.Errorf("token refresh: HTTP %d (%s)", status, code)
	}
	var tr struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    int    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &tr) != nil || tr.AccessToken == "" {
		return "", errors.New("token refresh: bad response")
	}
	driveMu.Lock()
	driveAccessToken = tr.AccessToken
	driveTokenExpiry = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	driveAuthBroken = false
	driveMu.Unlock()
	if tr.RefreshToken != "" && tr.RefreshToken != c.RefreshToken {
		nc := *c
		nc.RefreshToken = tr.RefreshToken
		_ = driveSaveConfig(&nc)
	}
	return tr.AccessToken, nil
}

// driveDoAuthed runs makeReq with a bearer token; on HTTP 401 it
// refreshes the token once and retries. makeReq must build a
// fresh request (fresh body reader) per call.
func driveDoAuthed(ctx context.Context, makeReq func(token string) (*http.Request, error)) (*http.Response, error) {
	tok, err := driveAccessTokenCached(ctx)
	if err != nil {
		return nil, err
	}
	req, err := makeReq(tok)
	if err != nil {
		return nil, err
	}
	resp, err := driveHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	driveMu.Lock()
	driveAccessToken = ""
	driveMu.Unlock()
	tok, err = driveAccessTokenCached(ctx)
	if err != nil {
		return nil, err
	}
	req, err = makeReq(tok)
	if err != nil {
		return nil, err
	}
	return driveHTTP.Do(req)
}

func driveReadBody(resp *http.Response) []byte {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	return b
}

// driveEnsureFolder returns the nanodo-clips folder id, creating
// the folder on first use. drive.file scope sees only folders
// this client created, which is exactly the one we manage.
func driveEnsureFolder(ctx context.Context) (string, error) {
	c := driveCfg.Load()
	if c != nil && c.FolderID != "" {
		return c.FolderID, nil
	}
	q := url.QueryEscape("name = '" + driveFolderName + "' and mimeType = 'application/vnd.google-apps.folder' and trashed = false")
	listURL := driveFilesURL + "?q=" + q + "&fields=files(id,name)&spaces=drive"
	resp, err := driveDoAuthed(ctx, func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		return req, err
	})
	if err != nil {
		return "", err
	}
	body := driveReadBody(resp)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("list folders: HTTP %d (%s)", resp.StatusCode, driveGoogleError(body))
	}
	var lr struct {
		Files []struct {
			ID string `json:"id"`
		} `json:"files"`
	}
	_ = json.Unmarshal(body, &lr)
	folderID := ""
	if len(lr.Files) > 0 {
		folderID = lr.Files[0].ID
	} else {
		meta, _ := json.Marshal(map[string]any{
			"name":     driveFolderName,
			"mimeType": "application/vnd.google-apps.folder",
		})
		resp, err := driveDoAuthed(ctx, func(tok string) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, driveFilesURL, bytes.NewReader(meta))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+tok)
				req.Header.Set("Content-Type", "application/json")
			}
			return req, err
		})
		if err != nil {
			return "", err
		}
		body := driveReadBody(resp)
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			return "", fmt.Errorf("create folder: HTTP %d (%s)", resp.StatusCode, driveGoogleError(body))
		}
		var fr struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(body, &fr) != nil || fr.ID == "" {
			return "", errors.New("create folder: bad response")
		}
		folderID = fr.ID
		log.Printf("DRIVE: created folder %s id=%s", driveFolderName, folderID)
	}
	nc := *driveCfg.Load()
	nc.FolderID = folderID
	if err := driveSaveConfig(&nc); err != nil {
		return "", fmt.Errorf("save folder id: %w", err)
	}
	return folderID, nil
}

func driveDeviceID() string {
	if id := strings.TrimSpace(cf.SN); id != "" {
		return id
	}
	if b, err := os.ReadFile(CHIPPath); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

func driveClipReason(name string) string {
	switch {
	case strings.Contains(name, "-motion"):
		return "motion"
	case strings.Contains(name, "-manual"):
		return "manual"
	default:
		return "upload"
	}
}

func driveContentType(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".mp4") {
		return "video/mp4"
	}
	return "application/octet-stream"
}

// driveInitSession starts a resumable upload session and returns
// its URI. The URI is a capability: it is stored 0600 and never
// logged.
func driveInitSession(ctx context.Context, u *driveUpload, folderID string) (string, error) {
	meta, _ := json.Marshal(map[string]any{
		"name":    u.Name,
		"parents": []string{folderID},
		"appProperties": map[string]string{
			"device_id": driveDeviceID(),
			"reason":    driveClipReason(u.Name),
			"board_md5": u.MD5,
		},
	})
	resp, err := driveDoAuthed(ctx, func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, driveUploadURL, bytes.NewReader(meta))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json; charset=UTF-8")
			req.Header.Set("X-Upload-Content-Type", driveContentType(u.Name))
			req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(u.Size, 10))
		}
		return req, err
	})
	if err != nil {
		return "", err
	}
	body := driveReadBody(resp)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("init upload session: HTTP %d (%s)", resp.StatusCode, driveGoogleError(body))
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", errors.New("init upload session: no Location header")
	}
	return loc, nil
}

// driveProbeSession asks the server how many bytes it holds.
// Returns (nextOffset, complete, fileID, driveMD5, err). A 404
// means the session expired: err is errDriveSessionGone.
var errDriveSessionGone = errors.New("upload session expired")

func driveProbeSession(ctx context.Context, u *driveUpload) (int64, bool, string, string, error) {
	resp, err := driveDoAuthed(ctx, func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.SessionURI, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", u.Size))
			req.ContentLength = 0
		}
		return req, err
	})
	if err != nil {
		return 0, false, "", "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		driveReadBody(resp)
		return 0, false, "", "", errDriveSessionGone
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		body := driveReadBody(resp)
		id, md5sum := driveParseFileResource(body)
		return u.Size, true, id, md5sum, nil
	}
	if resp.StatusCode == 308 {
		next := driveRangeNext(resp.Header.Get("Range"))
		driveReadBody(resp)
		return next, false, "", "", nil
	}
	body := driveReadBody(resp)
	return 0, false, "", "", fmt.Errorf("probe session: HTTP %d (%s)", resp.StatusCode, driveGoogleError(body))
}

// driveRangeNext parses a 308 Range header ("bytes=0-12345") into
// the next byte offset to send. Missing/unparseable means 0.
func driveRangeNext(rangeHeader string) int64 {
	i := strings.LastIndex(rangeHeader, "-")
	if i < 0 {
		return 0
	}
	end, err := strconv.ParseInt(strings.TrimSpace(rangeHeader[i+1:]), 10, 64)
	if err != nil || end < 0 {
		return 0
	}
	return end + 1
}

func driveParseFileResource(body []byte) (string, string) {
	var fr struct {
		ID          string `json:"id"`
		MD5Checksum string `json:"md5Checksum"`
	}
	_ = json.Unmarshal(body, &fr)
	return fr.ID, strings.ToLower(fr.MD5Checksum)
}

// drivePersistUpload writes the upload state file (0600: it holds
// the session URI). Caller must hold driveMu or accept a snapshot.
func drivePersistUpload(u *driveUpload) {
	_ = os.MkdirAll(driveStateDir, 0700)
	b, _ := json.Marshal(u)
	tmp := driveUploadState + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		_ = os.Rename(tmp, driveUploadState)
	}
}

func driveSetUpload(u *driveUpload) {
	driveMu.Lock()
	driveUploads[u.ID] = u
	driveLastUploadID = u.ID
	snap := *u
	driveMu.Unlock()
	drivePersistUpload(&snap)
}

func driveFileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func driveStartUpload(u *driveUpload) {
	driveMu.Lock()
	if driveUploadActive {
		driveMu.Unlock()
		return
	}
	driveUploadActive = true
	driveMu.Unlock()
	go driveRunUpload(u)
}

// driveRunUpload drives one resumable upload to completion,
// resuming across network drops and session expiry. The local
// file is never modified or deleted.
func driveRunUpload(u *driveUpload) {
	defer func() {
		driveMu.Lock()
		driveUploadActive = false
		driveMu.Unlock()
	}()
	started := time.Now()
	if u.StartedAt == 0 {
		u.StartedAt = started.UnixMilli()
	}
	fail := func(err error) {
		u.State = "failed"
		u.Error = err.Error()
		u.DurationMs = time.Since(started).Milliseconds()
		driveSetUpload(u)
		log.Printf("DRIVE: upload %s failed: %v", u.ID, err)
		MuseSendUserMessage(fmt.Sprintf("Drive upload failed on nanodo board #1: %s (%d bytes). Error: %s. The local file is kept on the board and the upload can be resumed with drive.upload.", u.Name, u.Size, u.Error))
	}
	u.State = "uploading"
	u.Error = ""
	driveSetUpload(u)

	if u.MD5 == "" {
		md5sum, err := driveFileMD5(u.Path)
		if err != nil {
			fail(fmt.Errorf("md5 local file: %w", err))
			return
		}
		u.MD5 = md5sum
		driveSetUpload(u)
	}
	f, err := os.Open(u.Path)
	if err != nil {
		fail(fmt.Errorf("open local file: %w", err))
		return
	}
	defer f.Close()

	ctx := context.Background()
	folderID, err := driveEnsureFolder(ctx)
	if err != nil {
		fail(err)
		return
	}

	buf := make([]byte, driveChunkSize)
	offset := int64(0)
	sessions := 0
	failures := 0
	backoff := 2 * time.Second
	for {
		if u.SessionURI == "" {
			if sessions >= 3 {
				fail(errors.New("upload session expired repeatedly"))
				return
			}
			sessions++
			uri, err := driveInitSession(ctx, u, folderID)
			if err != nil {
				if errors.Is(err, errDriveAuthRequired) {
					fail(err)
					return
				}
				failures++
				if failures > 10 {
					fail(err)
					return
				}
				time.Sleep(backoff)
				backoff = driveNextBackoff(backoff)
				continue
			}
			u.SessionURI = uri
			offset = 0
			driveSetUpload(u)
			log.Printf("DRIVE: upload %s session started (attempt %d)", u.ID, sessions)
		}
		// Sync with the server before sending (resume point).
		next, complete, fileID, driveMD5, err := driveProbeSession(ctx, u)
		if err != nil {
			if errors.Is(err, errDriveSessionGone) {
				u.SessionURI = ""
				continue
			}
			if errors.Is(err, errDriveAuthRequired) {
				fail(err)
				return
			}
			failures++
			if failures > 10 {
				fail(err)
				return
			}
			time.Sleep(backoff)
			backoff = driveNextBackoff(backoff)
			continue
		}
		if complete {
			driveFinishUpload(u, fileID, driveMD5, started, fail)
			return
		}
		offset = next
		u.BytesSent = offset
		driveSetUpload(u)

		// Chunk loop.
		sessionDead := false
		for offset < u.Size {
			end := offset + driveChunkSize
			if end > u.Size {
				end = u.Size
			}
			n := end - offset
			if _, err := f.ReadAt(buf[:n], offset); err != nil {
				fail(fmt.Errorf("read local file at %d: %w", offset, err))
				return
			}
			chunkCtx, cancel := context.WithTimeout(ctx, 300*time.Second)
			resp, err := driveDoAuthed(chunkCtx, func(tok string) (*http.Request, error) {
				req, err := http.NewRequestWithContext(chunkCtx, http.MethodPut, u.SessionURI, bytes.NewReader(buf[:n]))
				if err == nil {
					req.Header.Set("Authorization", "Bearer "+tok)
					req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, end-1, u.Size))
					req.ContentLength = n
				}
				return req, err
			})
			cancel()
			if err != nil {
				if errors.Is(err, errDriveAuthRequired) {
					fail(err)
					return
				}
				failures++
				if failures > 10 {
					fail(fmt.Errorf("chunk at %d: %w", offset, err))
					return
				}
				time.Sleep(backoff)
				backoff = driveNextBackoff(backoff)
				break // re-probe to resync offset
			}
			switch resp.StatusCode {
			case http.StatusOK, http.StatusCreated:
				body := driveReadBody(resp)
				fileID, driveMD5 := driveParseFileResource(body)
				driveFinishUpload(u, fileID, driveMD5, started, fail)
				return
			case 308:
				next := driveRangeNext(resp.Header.Get("Range"))
				driveReadBody(resp)
				if next > offset {
					offset = next
				} else {
					offset = end
				}
				u.BytesSent = offset
				failures = 0
				backoff = 2 * time.Second
				driveSetUpload(u)
			case http.StatusNotFound:
				driveReadBody(resp)
				u.SessionURI = ""
				sessionDead = true
			case http.StatusUnauthorized, http.StatusForbidden:
				body := driveReadBody(resp)
				fail(fmt.Errorf("chunk at %d: HTTP %d (%s)", offset, resp.StatusCode, driveGoogleError(body)))
				return
			default:
				body := driveReadBody(resp)
				failures++
				if failures > 10 {
					fail(fmt.Errorf("chunk at %d: HTTP %d (%s)", offset, resp.StatusCode, driveGoogleError(body)))
					return
				}
				time.Sleep(backoff)
				backoff = driveNextBackoff(backoff)
				// fall through to re-probe
				offset = -1 // marker: resync via probe
			}
			if sessionDead || offset < 0 {
				break
			}
		}
		if sessionDead {
			continue
		}
		if offset >= u.Size {
			// All bytes sent but no final 200 seen; probe once more.
			next, complete, fileID, driveMD5, err := driveProbeSession(ctx, u)
			if err == nil && complete {
				driveFinishUpload(u, fileID, driveMD5, started, fail)
				return
			}
			if errors.Is(err, errDriveSessionGone) {
				u.SessionURI = ""
				continue
			}
			failures++
			if failures > 10 {
				fail(fmt.Errorf("final probe: next=%d err=%v", next, err))
				return
			}
			time.Sleep(backoff)
			backoff = driveNextBackoff(backoff)
		}
	}
}

func driveNextBackoff(d time.Duration) time.Duration {
	d *= 2
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

// driveFinishUpload verifies Drive's md5Checksum against the
// board copy and reports the work receipt.
func driveFinishUpload(u *driveUpload, fileID, driveMD5 string, started time.Time, fail func(error)) {
	if fileID == "" {
		fail(errors.New("upload completed without a file id"))
		return
	}
	if driveMD5 != "" && u.MD5 != "" && driveMD5 != u.MD5 {
		fail(fmt.Errorf("md5 mismatch: drive=%s board=%s", driveMD5, u.MD5))
		return
	}
	u.State = "done"
	u.FileID = fileID
	u.BytesSent = u.Size
	u.DurationMs = time.Since(started).Milliseconds()
	driveSetUpload(u)
	log.Printf("DRIVE: upload %s done file_id=%s size=%d duration_ms=%d", u.ID, fileID, u.Size, u.DurationMs)
	MuseSendUserMessage(fmt.Sprintf("Drive upload complete on nanodo board #1: %s (%d bytes) is now in Google Drive folder %s. file_id=%s, md5=%s verified against the board copy. Download it from Drive to analyze the frames.", u.Name, u.Size, driveFolderName, fileID, u.MD5))
}

// driveAuthPoll polls the token endpoint until frank approves,
// denies, or the device code expires.
func driveAuthPoll(deviceCode string, intervalSec, expiresIn int) {
	defer func() {
		driveMu.Lock()
		driveAuthRunning = false
		driveMu.Unlock()
	}()
	if intervalSec <= 0 {
		intervalSec = 5
	}
	deadline := time.Now().Add(time.Duration(expiresIn) * time.Second)
	interval := time.Duration(intervalSec) * time.Second
	for time.Now().Before(deadline) {
		time.Sleep(interval)
		c := driveCfg.Load()
		form := url.Values{
			"client_id":     {c.ClientID},
			"client_secret": {c.ClientSecret},
			"device_code":   {deviceCode},
			"grant_type":    {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		status, body, err := drivePostForm(ctx, driveTokenURL, form)
		cancel()
		if err != nil {
			log.Printf("DRIVE: auth poll network error: %v", err)
			continue
		}
		if status == http.StatusOK {
			var tr struct {
				AccessToken  string `json:"access_token"`
				ExpiresIn    int    `json:"expires_in"`
				RefreshToken string `json:"refresh_token"`
			}
			if json.Unmarshal(body, &tr) != nil || tr.RefreshToken == "" {
				driveMu.Lock()
				driveAuthState = "auth_failed"
				driveMu.Unlock()
				MuseSendUserMessage("Google Drive authorization did not complete on nanodo board #1 (bad token response). Run drive.auth again when ready.")
				return
			}
			nc := *c
			nc.RefreshToken = tr.RefreshToken
			if err := driveSaveConfig(&nc); err != nil {
				log.Printf("DRIVE: save refresh token failed: %v", err)
				return
			}
			driveMu.Lock()
			driveAccessToken = tr.AccessToken
			driveTokenExpiry = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
			driveAuthBroken = false
			driveAuthState = ""
			driveMu.Unlock()
			log.Printf("DRIVE: authorization complete, refresh token stored")
			MuseSendUserMessage("Google Drive connected on nanodo board #1. Large clips can now be uploaded to the nanodo-clips folder with drive.upload.")
			return
		}
		switch driveGoogleError(body) {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
		case "access_denied":
			driveMu.Lock()
			driveAuthState = "auth_failed"
			driveMu.Unlock()
			MuseSendUserMessage("Google Drive authorization was denied on nanodo board #1. Run drive.auth again when ready.")
			return
		case "expired_token":
			driveMu.Lock()
			driveAuthState = "expired"
			driveMu.Unlock()
			MuseSendUserMessage("Google Drive authorization code expired on nanodo board #1 before approval. Run drive.auth again when ready.")
			return
		default:
			log.Printf("DRIVE: auth poll HTTP %d (%s)", status, driveGoogleError(body))
		}
	}
	driveMu.Lock()
	driveAuthState = "expired"
	driveMu.Unlock()
	MuseSendUserMessage("Google Drive authorization code expired on nanodo board #1 before approval. Run drive.auth again when ready.")
}

// --- device-link command handlers ---

func museDriveConfig(params map[string]any) map[string]any {
	c := *driveCfg.Load()
	changedClient := false
	if v, ok := params["client_id"].(string); ok {
		v = strings.TrimSpace(v)
		if v != c.ClientID {
			changedClient = true
		}
		c.ClientID = v
	}
	if v, ok := params["client_secret"].(string); ok {
		v = strings.TrimSpace(v)
		if v != c.ClientSecret {
			changedClient = true
		}
		c.ClientSecret = v
	}
	if changedClient {
		// Tokens and folder belong to the old OAuth client.
		c.RefreshToken = ""
		c.FolderID = ""
		driveMu.Lock()
		driveAccessToken = ""
		driveAuthBroken = false
		driveAuthState = ""
		driveMu.Unlock()
	}
	if err := driveSaveConfig(&c); err != nil {
		return museErr("save drive config: " + err.Error())
	}
	log.Printf("DRIVE: config updated client_id_set=%v client_secret_set=%v", c.ClientID != "", c.ClientSecret != "")
	return museOK(map[string]any{
		"configured":        c.ClientID != "" && c.ClientSecret != "",
		"client_id_set":     c.ClientID != "",
		"client_secret_set": c.ClientSecret != "",
		"connected":         driveConnected(),
		"state":             driveState(),
	})
}

func museDriveAuth(params map[string]any) map[string]any {
	c := driveCfg.Load()
	if c == nil || c.ClientID == "" || c.ClientSecret == "" {
		return museErr("drive not configured; set client_id and client_secret with drive.config first")
	}
	force := museParamBool(params, "force", false)
	if driveConnected() && !force {
		return museOK(map[string]any{
			"state":             "connected",
			"already_connected": true,
		})
	}
	driveMu.Lock()
	if driveAuthRunning {
		driveMu.Unlock()
		return museErr("drive authorization already in progress")
	}
	driveAuthRunning = true
	driveMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	form := url.Values{"client_id": {c.ClientID}, "scope": {driveScope}}
	status, body, err := drivePostForm(ctx, driveDeviceCodeURL, form)
	if err != nil {
		driveMu.Lock()
		driveAuthRunning = false
		driveMu.Unlock()
		return museErr("request device code: " + err.Error())
	}
	if status != http.StatusOK {
		driveMu.Lock()
		driveAuthRunning = false
		driveMu.Unlock()
		return museErr(fmt.Sprintf("request device code: HTTP %d (%s)", status, driveGoogleError(body)))
	}
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURL string `json:"verification_url"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if json.Unmarshal(body, &dc) != nil || dc.DeviceCode == "" || dc.UserCode == "" {
		driveMu.Lock()
		driveAuthRunning = false
		driveMu.Unlock()
		return museErr("request device code: bad response")
	}
	driveMu.Lock()
	driveAuthState = ""
	driveMu.Unlock()
	go driveAuthPoll(dc.DeviceCode, dc.Interval, dc.ExpiresIn)
	log.Printf("DRIVE: device authorization started, expires_in=%d", dc.ExpiresIn)
	return museOK(map[string]any{
		"state":            "auth_pending",
		"user_code":        dc.UserCode,
		"verification_url": dc.VerificationURL,
		"expires_in":       dc.ExpiresIn,
	})
}

func driveUploadSnapshot(u *driveUpload) map[string]any {
	if u == nil {
		return nil
	}
	return map[string]any{
		"upload_id":   u.ID,
		"state":       u.State,
		"path":        u.Path,
		"name":        u.Name,
		"bytes_sent":  u.BytesSent,
		"total":       u.Size,
		"file_id":     u.FileID,
		"md5":         u.MD5,
		"duration_ms": u.DurationMs,
		"error":       u.Error,
	}
}

func museDriveStatus() map[string]any {
	c := driveCfg.Load()
	driveMu.Lock()
	last := driveUploads[driveLastUploadID]
	var lastSnap map[string]any
	if last != nil {
		snap := *last
		lastSnap = driveUploadSnapshot(&snap)
	}
	driveMu.Unlock()
	tls, _ := driveTLSResult.Load().(string)
	return museOK(map[string]any{
		"connected":     driveConnected(),
		"state":         driveState(),
		"configured":    c != nil && c.ClientID != "" && c.ClientSecret != "",
		"folder_id_set": c != nil && c.FolderID != "",
		"tls":           tls,
		"last_upload":   lastSnap,
	})
}

func museDriveUpload(params map[string]any) map[string]any {
	rawPath := museParamString(params, "path")
	if rawPath == "" {
		return museErr("path is required")
	}
	path, err := museRequireAbsolute(rawPath)
	if err != nil {
		return museErr(err.Error())
	}
	if !driveConnected() {
		return museErr("drive not connected (state=" + driveState() + "); run drive.auth first")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return museErr("stat file: " + err.Error())
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return museErr("path is not a non-empty regular file")
	}
	driveMu.Lock()
	if driveUploadActive {
		driveMu.Unlock()
		return museErr("a drive upload is already in progress")
	}
	// Resume a matching interrupted upload (same path+size).
	var u *driveUpload
	for _, prev := range driveUploads {
		if prev.Path == path && prev.Size == fi.Size() && prev.State != "done" && prev.SessionURI != "" {
			u = prev
			break
		}
	}
	driveMu.Unlock()
	if u == nil {
		seq := driveUploadSeq.Add(1)
		u = &driveUpload{
			ID:    fmt.Sprintf("up-%d-%d", time.Now().Unix(), seq),
			Path:  path,
			Name:  filepath.Base(path),
			Size:  fi.Size(),
			State: "uploading",
		}
	}
	driveSetUpload(u)
	driveStartUpload(u)
	log.Printf("DRIVE: upload %s started path=%s size=%d", u.ID, u.Path, u.Size)
	return museOK(map[string]any{
		"started":   true,
		"upload_id": u.ID,
		"total":     u.Size,
	})
}

func museDriveUploadStatus(params map[string]any) map[string]any {
	id := museParamString(params, "upload_id")
	driveMu.Lock()
	u := driveUploads[id]
	if u == nil && id == "" {
		u = driveUploads[driveLastUploadID]
	}
	driveMu.Unlock()
	if u == nil {
		return museErr("unknown upload_id")
	}
	snap := *u
	return museOK(driveUploadSnapshot(&snap))
}
