package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log"
	"nd-v26bx/mqttchannel"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
)

var mqttSignalOnline atomic.Bool
var mqttAppConnected atomic.Bool
var mqttActive atomic.Pointer[mqttchannel.Channel]
var mqttRightButtonKnown atomic.Bool
var mqttRightButtonActive atomic.Bool

func rightButtonMQTTState() map[string]any {
	known := mqttRightButtonKnown.Load()
	active := mqttRightButtonActive.Load()
	var level any
	if known {
		level = 1
		if active {
			level = 0
		}
	}
	return map[string]any{"name": "电平触发", "source": "right_button",
		"gpio": extGPIO3Pin, "activeLow": true, "available": known,
		"active": active, "level": level, "synthetic": false}
}

func reportMQTTInputState() {
	if channel := mqttActive.Load(); channel != nil {
		_ = channel.ReportStatus()
	}
}

// PublishMQTTEvent provides a nonblocking integration point for future detectors.
// Callers must supply event facts only, never camera URLs, passwords or images.
func PublishMQTTEvent(kind string, data any) error {
	if c := mqttActive.Load(); c != nil {
		return c.Event(kind, data)
	}
	return net.ErrClosed
}

func startMQTTChannel(id string) {
	path := os.Getenv("NANODO_MQTT_CONFIG")
	if path == "" {
		path = "/usr/local/bin/mqtt.json"
	}
	raw, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		log.Println("MQTT: disabled (no mqtt.json)")
		return
	}
	if e != nil {
		log.Println("MQTT: cannot read configuration")
		return
	}
	var cfg mqttchannel.Config
	if json.Unmarshal(raw, &cfg) != nil {
		log.Println("MQTT: invalid configuration")
		return
	}
	if !cfg.Enabled {
		log.Println("MQTT: disabled")
		return
	}
	if e = cfg.Validate(); e != nil {
		log.Println("MQTT: invalid endpoint or configuration")
		return
	}
	started := time.Now()
	snapshot := func() any {
		ips := map[string][]string{}
		for _, name := range []string{"wlan0", "eth0", "usb0"} {
			if i, e := net.InterfaceByName(name); e == nil {
				if aa, e := i.Addrs(); e == nil {
					for _, a := range aa {
						if ip, ok := a.(*net.IPNet); ok && ip.IP.To4() != nil {
							ips[name] = append(ips[name], ip.IP.String())
						}
					}
				}
			}
		}
		result := map[string]any{"uptimeSeconds": int(time.Since(started).Seconds()), "interfaces": ips, "signalOnline": mqttSignalOnline.Load(), "webrtcConnected": mqttAppConnected.Load(), "firmware": "nd-v26bx-mqtt-local-record-20261208", "inputs": map[string]any{"rightButton": rightButtonMQTTState()}, "recorder": recorderState(), "duty": dutyTelemetryMap(), "local_compute": localComputeTelemetryMap()}
		if b, e := os.ReadFile("/tmp/nanodo-mqtt/motion.json"); e == nil {
			var state any
			if json.Unmarshal(b, &state) == nil {
				result["motion"] = state
			}
		}
		return result
	}
	go func() {
		for {
			c, e := mqttchannel.New(cfg, id, snapshot)
			if e != nil {
				log.Println("MQTT: initialization failed; retry in 30s")
				time.Sleep(30 * time.Second)
				continue
			}
			mqttActive.Store(c)
			// Commands that reach the program: set_motion opens or closes
			// the motion-detection switch (default off); record starts a
			// local clip; delete_clips removes finished clips. Duty is
			// deliberately not an MQTT command (-25): Muse sets duty
			// only through duty.set on the device link, because the
			// page's authority is lower than Muse's and end users do
			// not know what duty is. The handler must not block;
			// applyMotionCommand only flips atomics and, on disarm,
			// stops the decoder/camera.
			c.SetCommandHandler(func(cmd mqttchannel.Command) {
				if cmd.Type == "record" {
					var d mqttchannel.RecordData
					if len(cmd.Data) > 0 {
						if e := json.Unmarshal(cmd.Data, &d); e != nil {
							log.Printf("MQTT: invalid record data: %v", e)
							return
						}
					}
					// startClipRecording returns at once; the clip is written
					// on its own goroutine, so this handler never blocks.
					if name, e := startClipRecording(d.RecordSeconds, d.Reason); e != nil {
						log.Printf("MQTT: local clip failed: %v", e)
					} else {
						log.Printf("MQTT: local clip started %s", name)
					}
					return
				}
				if cmd.Type == "delete_clips" {
					n := deleteAllClips()
					_ = PublishMQTTEvent("clips_deleted", map[string]any{"count": n, "deleted": n})
					return
				}
				if cmd.Type != "set_motion" {
					return
				}
				var d mqttchannel.SetMotionData
				if len(cmd.Data) > 0 {
					if e := json.Unmarshal(cmd.Data, &d); e != nil {
						log.Printf("MQTT: invalid set_motion data: %v", e)
						return
					}
				}
				applyMotionCommand(d.Armed, d.ThresholdPercent)
			})
			// Run is independent of video/control threads. Errors never terminate main.
			if e = c.Run(context.Background()); e != nil {
				log.Println("MQTT: session ended; retry in 5s")
			}
			mqttActive.CompareAndSwap(c, nil)
			time.Sleep(5 * time.Second)
		}
	}()
	if cfg.SocketPath != "" {
		go serveMQTTProducer(cfg.SocketPath)
	}
	startMotionDetector(raw)
}

// A local owner-only Unix socket accepts detector/sensor reports, not commands.
// No TCP listener and no shell execution. Bounded lines and deadlines.
func serveMQTTProducer(path string) {
	if path != "/tmp/nanodo-mqtt/events.sock" {
		log.Println("MQTT: socketPath must be /tmp/nanodo-mqtt/events.sock")
		return
	}
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return
	}
	_ = os.Chmod(filepath.Dir(path), 0700)
	// Keep a live producer socket; remove only a confirmed stale socket.
	if st, e := os.Lstat(path); e == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return
		}
		probe, dialErr := net.DialTimeout("unix", path, time.Second)
		if dialErr == nil {
			probe.Close()
			return
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return
		}
		if os.Remove(path) != nil {
			return
		}
	}
	l, e := net.Listen("unix", path)
	if e != nil {
		log.Println("MQTT: producer socket unavailable")
		return
	}
	defer l.Close()
	defer os.Remove(path)
	_ = os.Chmod(path, 0600)
	for {
		conn, e := l.Accept()
		if e != nil {
			return
		}
		func() {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			s := bufio.NewScanner(conn)
			s.Buffer(make([]byte, 1024), 8192)
			if !s.Scan() {
				return
			}
			var p struct {
				Type    string             `json:"type"`
				Data    json.RawMessage    `json:"data"`
				Sensors map[string]float64 `json:"sensors"`
			}
			if json.Unmarshal(s.Bytes(), &p) != nil {
				return
			}
			var e error
			if p.Type == "sensors" {
				if c := mqttActive.Load(); c != nil {
					e = c.Sensor(p.Sensors)
				} else {
					e = net.ErrClosed
				}
			} else {
				e = PublishMQTTEvent(p.Type, p.Data)
			}
			if e != nil {
				_, _ = conn.Write([]byte("{\"ok\":false}\n"))
			} else {
				_, _ = conn.Write([]byte("{\"ok\":true,\"status\":\"queued_not_delivered\"}\n"))
			}
		}()
	}
}
