package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/pion/webrtc/v3"
)

func onvifString(message map[string]interface{}, key string, fallback string) string {
	v, ok := message[key]
	if !ok || v == nil {
		return fallback
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s != "" {
			return s
		}
	}
	return fallback
}

func onvifFloat(message map[string]interface{}, key string, fallback float64) float64 {
	v, ok := message[key]
	if !ok || v == nil {
		return fallback
	}

	switch value := v.(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
			return f
		}
	}

	return fallback
}

func onvifInt(message map[string]interface{}, key string, fallback int) int {
	v, ok := message[key]
	if !ok || v == nil {
		return fallback
	}

	switch value := v.(type) {
	case float64:
		return int(value)
	case float32:
		return int(value)
	case int:
		return value
	case int64:
		return int(value)
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return i
		}
	}

	return fallback
}

func clampONVIFSpeed(v float64) float64 {
	if v < 0.0 {
		return 0.0
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}

func sendONVIFSOAP(cameraIP, user, password, servicePath, xmlBody, soapAction string) error {
	_, err := sendONVIFSOAPResponse(cameraIP, user, password, servicePath, xmlBody, soapAction)
	return err
}

func sendONVIFSOAPResponse(cameraIP, user, password, servicePath, xmlBody, soapAction string) ([]byte, error) {
	if cameraIP == "" {
		return nil, fmt.Errorf("empty camera_ip")
	}

	if servicePath == "" {
		servicePath = "/onvif/ptz_service"
	}

	ptzURL := "http://" + cameraIP + servicePath

	req, err := http.NewRequest("POST", ptzURL, bytes.NewBufferString(xmlBody))
	if err != nil {
		return nil, err
	}

	// 海康 ONVIF 常用 WS-Security UsernameToken Digest。
	// 认证信息已经放在 SOAP Header 里，这里不要再用 Basic Auth。
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	req.Header.Set("SOAPAction", soapAction)

	client := &http.Client{
		Timeout: 3 * time.Second,
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	log.Printf("ONVIF PTZ response status=%s body=%s", resp.Status, string(body))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return body, fmt.Errorf("onvif http status %s", resp.Status)
	}

	return body, nil
}

func buildONVIFWSSEHeader(user, password string) string {
	if user == "" {
		return ""
	}

	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		nonce = []byte(fmt.Sprintf("%d", time.Now().UnixNano()))
	}

	created := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	h := sha1.New()
	h.Write(nonce)
	h.Write([]byte(created))
	h.Write([]byte(password))

	passwordDigest := base64.StdEncoding.EncodeToString(h.Sum(nil))
	nonceBase64 := base64.StdEncoding.EncodeToString(nonce)

	return fmt.Sprintf(`
  <soap:Header>
    <wsse:Security soap:mustUnderstand="1"
      xmlns:wsse="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
      xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">
      <wsse:UsernameToken>
        <wsse:Username>%s</wsse:Username>
        <wsse:Password
          Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</wsse:Password>
        <wsse:Nonce
          EncodingType="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-soap-message-security-1.0#Base64Binary">%s</wsse:Nonce>
        <wsu:Created>%s</wsu:Created>
      </wsse:UsernameToken>
    </wsse:Security>
  </soap:Header>`,
		xmlEscape(user),
		passwordDigest,
		nonceBase64,
		created,
	)
}

func buildONVIFContinuousMoveXML(user, password, profileToken string, pan float64, tilt float64, zoom float64) string {
	profileToken = xmlEscape(profileToken)
	header := buildONVIFWSSEHeader(user, password)

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope"
               xmlns:ptz="http://www.onvif.org/ver20/ptz/wsdl"
               xmlns:tt="http://www.onvif.org/ver10/schema">
%s
  <soap:Body>
    <ptz:ContinuousMove>
      <ptz:ProfileToken>%s</ptz:ProfileToken>
      <ptz:Velocity>
        <tt:PanTilt x="%.3f" y="%.3f"/>
        <tt:Zoom x="%.3f"/>
      </ptz:Velocity>
    </ptz:ContinuousMove>
  </soap:Body>
</soap:Envelope>`, header, profileToken, pan, tilt, zoom)
}

func buildONVIFStopXML(user, password, profileToken string) string {
	profileToken = xmlEscape(profileToken)
	header := buildONVIFWSSEHeader(user, password)

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope"
               xmlns:ptz="http://www.onvif.org/ver20/ptz/wsdl">
%s
  <soap:Body>
    <ptz:Stop>
      <ptz:ProfileToken>%s</ptz:ProfileToken>
      <ptz:PanTilt>true</ptz:PanTilt>
      <ptz:Zoom>true</ptz:Zoom>
    </ptz:Stop>
  </soap:Body>
</soap:Envelope>`, header, profileToken)
}

type onvifPresetInfo struct {
	Token string `json:"token"`
	Name  string `json:"name"`
}

type onvifPresetXML struct {
	Token string `xml:"token,attr"`
	Name  string `xml:"Name"`
}

type onvifGetPresetsEnvelope struct {
	Body struct {
		GetPresetsResponse struct {
			Presets []onvifPresetXML `xml:"Preset"`
		} `xml:"GetPresetsResponse"`
	} `xml:"Body"`
}

type onvifSetPresetEnvelope struct {
	Body struct {
		SetPresetResponse struct {
			PresetToken string `xml:"PresetToken"`
		} `xml:"SetPresetResponse"`
	} `xml:"Body"`
}

func buildONVIFGetPresetsXML(user, password, profileToken string) string {
	profileToken = xmlEscape(profileToken)
	header := buildONVIFWSSEHeader(user, password)

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope"
               xmlns:ptz="http://www.onvif.org/ver20/ptz/wsdl">
%s
  <soap:Body>
    <ptz:GetPresets>
      <ptz:ProfileToken>%s</ptz:ProfileToken>
    </ptz:GetPresets>
  </soap:Body>
</soap:Envelope>`, header, profileToken)
}

func buildONVIFGotoPresetXML(user, password, profileToken, presetToken string) string {
	profileToken = xmlEscape(profileToken)
	presetToken = xmlEscape(presetToken)
	header := buildONVIFWSSEHeader(user, password)

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope"
               xmlns:ptz="http://www.onvif.org/ver20/ptz/wsdl">
%s
  <soap:Body>
    <ptz:GotoPreset>
      <ptz:ProfileToken>%s</ptz:ProfileToken>
      <ptz:PresetToken>%s</ptz:PresetToken>
    </ptz:GotoPreset>
  </soap:Body>
</soap:Envelope>`, header, profileToken, presetToken)
}

func buildONVIFSetPresetXML(user, password, profileToken, presetName, presetToken string) string {
	profileToken = xmlEscape(profileToken)
	presetName = xmlEscape(presetName)
	presetToken = xmlEscape(presetToken)
	header := buildONVIFWSSEHeader(user, password)

	presetTokenXML := ""
	if presetToken != "" {
		presetTokenXML = fmt.Sprintf("\n      <ptz:PresetToken>%s</ptz:PresetToken>", presetToken)
	}

	presetNameXML := ""
	if presetName != "" {
		presetNameXML = fmt.Sprintf("\n      <ptz:PresetName>%s</ptz:PresetName>", presetName)
	}

	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<soap:Envelope xmlns:soap="http://www.w3.org/2003/05/soap-envelope"
               xmlns:ptz="http://www.onvif.org/ver20/ptz/wsdl">
%s
  <soap:Body>
    <ptz:SetPreset>
      <ptz:ProfileToken>%s</ptz:ProfileToken>%s%s
    </ptz:SetPreset>
  </soap:Body>
</soap:Envelope>`, header, profileToken, presetNameXML, presetTokenXML)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func onvifPTZStop(cameraIP, user, password, profileToken, servicePath string) error {
	xmlBody := buildONVIFStopXML(user, password, profileToken)
	return sendONVIFSOAP(
		cameraIP,
		user,
		password,
		servicePath,
		xmlBody,
		"http://www.onvif.org/ver20/ptz/wsdl/Stop",
	)
}

func onvifPTZMove(cameraIP, user, password, profileToken, servicePath, action string, speed float64, durationMS int) error {
	speed = clampONVIFSpeed(speed)

	var pan float64
	var tilt float64
	var zoom float64

	switch action {
	case "left":
		pan = -speed
	case "right":
		pan = speed
	case "up":
		tilt = speed
	case "down":
		tilt = -speed
	case "left_up":
		pan = -speed
		tilt = speed
	case "right_up":
		pan = speed
		tilt = speed
	case "left_down":
		pan = -speed
		tilt = -speed
	case "right_down":
		pan = speed
		tilt = -speed
	case "zoom_in":
		zoom = speed
	case "zoom_out":
		zoom = -speed
	default:
		return fmt.Errorf("unsupported onvif ptz action: %s", action)
	}

	xmlBody := buildONVIFContinuousMoveXML(user, password, profileToken, pan, tilt, zoom)

	if err := sendONVIFSOAP(
		cameraIP,
		user,
		password,
		servicePath,
		xmlBody,
		"http://www.onvif.org/ver20/ptz/wsdl/ContinuousMove",
	); err != nil {
		return err
	}

	if durationMS <= 0 {
		durationMS = 300
	}
	if durationMS > 3000 {
		durationMS = 3000
	}

	time.Sleep(time.Duration(durationMS) * time.Millisecond)

	return onvifPTZStop(cameraIP, user, password, profileToken, servicePath)
}

func onvifPTZGetPresets(cameraIP, user, password, profileToken, servicePath string) ([]onvifPresetInfo, error) {
	xmlBody := buildONVIFGetPresetsXML(user, password, profileToken)
	body, err := sendONVIFSOAPResponse(
		cameraIP,
		user,
		password,
		servicePath,
		xmlBody,
		"http://www.onvif.org/ver20/ptz/wsdl/GetPresets",
	)
	if err != nil {
		return nil, err
	}

	var env onvifGetPresetsEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("parse GetPresets response failed: %w", err)
	}

	presets := make([]onvifPresetInfo, 0, len(env.Body.GetPresetsResponse.Presets))
	for _, p := range env.Body.GetPresetsResponse.Presets {
		presets = append(presets, onvifPresetInfo{
			Token: strings.TrimSpace(p.Token),
			Name:  strings.TrimSpace(p.Name),
		})
	}

	return presets, nil
}

func resolveONVIFPresetToken(cameraIP, user, password, profileToken, servicePath, presetToken, presetName string) (string, []onvifPresetInfo, error) {
	presetToken = strings.TrimSpace(presetToken)
	presetName = strings.TrimSpace(presetName)

	if presetToken != "" {
		return presetToken, nil, nil
	}

	if presetName == "" {
		return "", nil, fmt.Errorf("missing preset_token or preset_name")
	}

	presets, err := onvifPTZGetPresets(cameraIP, user, password, profileToken, servicePath)
	if err != nil {
		return "", presets, err
	}

	for _, p := range presets {
		if strings.EqualFold(p.Name, presetName) || strings.EqualFold(p.Token, presetName) {
			return p.Token, presets, nil
		}
	}

	return "", presets, fmt.Errorf("preset not found by name or token: %s", presetName)
}

func onvifPTZGotoPreset(cameraIP, user, password, profileToken, servicePath, presetToken string) error {
	if strings.TrimSpace(presetToken) == "" {
		return fmt.Errorf("empty preset_token")
	}

	xmlBody := buildONVIFGotoPresetXML(user, password, profileToken, presetToken)
	return sendONVIFSOAP(
		cameraIP,
		user,
		password,
		servicePath,
		xmlBody,
		"http://www.onvif.org/ver20/ptz/wsdl/GotoPreset",
	)
}

func onvifPTZSetPreset(cameraIP, user, password, profileToken, servicePath, presetName, presetToken string) (string, error) {
	xmlBody := buildONVIFSetPresetXML(user, password, profileToken, presetName, presetToken)
	body, err := sendONVIFSOAPResponse(
		cameraIP,
		user,
		password,
		servicePath,
		xmlBody,
		"http://www.onvif.org/ver20/ptz/wsdl/SetPreset",
	)
	if err != nil {
		return "", err
	}

	var env onvifSetPresetEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		// Some cameras return an empty SetPreset response. In that case, keep the requested token.
		log.Printf("ONVIF SetPreset parse warning: %v", err)
		return presetToken, nil
	}

	returnedToken := strings.TrimSpace(env.Body.SetPresetResponse.PresetToken)
	if returnedToken != "" {
		return returnedToken, nil
	}
	return presetToken, nil
}

func handleONVIFPTZCommand(message map[string]interface{}, dc *webrtc.DataChannel) {
	action := onvifString(message, "action", "stop")
	cameraIP := onvifString(message, "camera_ip", "")
	user := onvifString(message, "user", "admin")
	password := onvifString(message, "password", "")
	profileToken := onvifString(message, "profile_token", "Profile_1")
	servicePath := onvifString(message, "service_path", "/onvif/ptz_service")
	speed := onvifFloat(message, "speed", 0.4)
	durationMS := onvifInt(message, "duration_ms", 300)
	presetToken := onvifString(message, "preset_token", "")
	if presetToken == "" {
		presetToken = onvifString(message, "presetToken", "")
	}
	if presetToken == "" {
		presetToken = onvifString(message, "token", "")
	}
	presetName := onvifString(message, "preset_name", "")
	if presetName == "" {
		presetName = onvifString(message, "presetName", "")
	}
	if presetName == "" {
		// Friendly short field for AI agents / WebApp: {preset:"home"} means preset name.
		presetName = onvifString(message, "preset", "")
	}
	if presetName == "" {
		presetName = onvifString(message, "name", "")
	}

	log.Printf("ONVIF PTZ: action=%s camera_ip=%s user=%s profile=%s speed=%.2f duration_ms=%d preset_token=%s preset_name=%s",
		action, cameraIP, user, profileToken, speed, durationMS, presetToken, presetName)

	showOLEDLines("ONVIF PTZ", action, cameraIP, "")

	sendFailed := func(err error) {
		log.Println("ONVIF PTZ failed:", err)
		showOLEDLines("ONVIF PTZ", "FAILED", action, "")

		sendJSONToPC(dc, map[string]interface{}{
			"cmd":    "onvif_ptz_status",
			"status": "failed",
			"action": action,
			"reason": err.Error(),
		})
	}

	sendOK := func(extra map[string]interface{}) {
		log.Println("ONVIF PTZ success:", action)
		showOLEDLines("ONVIF PTZ", "OK", action, "")

		msg := map[string]interface{}{
			"cmd":    "onvif_ptz_status",
			"status": "ok",
			"action": action,
		}
		for k, v := range extra {
			msg[k] = v
		}
		sendJSONToPC(dc, msg)
	}

	switch action {
	case "get_presets", "list_presets":
		presets, err := onvifPTZGetPresets(cameraIP, user, password, profileToken, servicePath)
		if err != nil {
			sendFailed(err)
			return
		}
		sendOK(map[string]interface{}{
			"presets": presets,
			"count":   len(presets),
		})
		return

	case "goto_preset", "gotoPreset":
		resolvedToken, presets, err := resolveONVIFPresetToken(cameraIP, user, password, profileToken, servicePath, presetToken, presetName)
		if err != nil {
			sendFailed(err)
			return
		}
		if err := onvifPTZGotoPreset(cameraIP, user, password, profileToken, servicePath, resolvedToken); err != nil {
			sendFailed(err)
			return
		}
		extra := map[string]interface{}{
			"preset_token": resolvedToken,
		}
		if presetName != "" {
			extra["preset_name"] = presetName
		}
		if presets != nil {
			extra["presets"] = presets
		}
		sendOK(extra)
		return

	case "set_preset", "setPreset":
		returnedToken, err := onvifPTZSetPreset(cameraIP, user, password, profileToken, servicePath, presetName, presetToken)
		if err != nil {
			sendFailed(err)
			return
		}
		sendOK(map[string]interface{}{
			"preset_token": returnedToken,
			"preset_name":  presetName,
		})
		return

	case "goto_home":
		// Friendly alias: try a preset named "home". This avoids relying on camera-specific home/zero-position behavior.
		resolvedToken, presets, err := resolveONVIFPresetToken(cameraIP, user, password, profileToken, servicePath, presetToken, "home")
		if err != nil {
			sendFailed(err)
			return
		}
		if err := onvifPTZGotoPreset(cameraIP, user, password, profileToken, servicePath, resolvedToken); err != nil {
			sendFailed(err)
			return
		}
		sendOK(map[string]interface{}{
			"preset_token": resolvedToken,
			"preset_name":  "home",
			"presets":      presets,
		})
		return

	case "stop":
		if err := onvifPTZStop(cameraIP, user, password, profileToken, servicePath); err != nil {
			sendFailed(err)
			return
		}
		sendOK(nil)
		return

	default:
		if err := onvifPTZMove(cameraIP, user, password, profileToken, servicePath, action, speed, durationMS); err != nil {
			sendFailed(err)
			return
		}
		sendOK(nil)
		return
	}
}
