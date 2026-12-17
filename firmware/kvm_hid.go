package main

// KVM / HID 远程键鼠（数据通道 → /tmp/kvm_fifo → FunctionFS HID → 被控 PC）
//
// 设计要点：
//   1. 用 go:embed 把板端 HID 守护（ffs_hid.py）、启动脚本（ndkvm_hid.sh）和开机自启脚本
//      打进固件，首次运行/内容变化时自动写到板端，烧一个固件就带上 KVM 能力。
//   2. 固件启动后异步确保 gadget 已绑定 UDC 且角色是 device（顺序由 ndkvm_hid.sh 保证）。
//   3. WebApp 通过 WebRTC 数据通道发 JSON（cmd=kvm_*），这里转成守护认的行命令写进 FIFO。

import (
	"crypto/md5"
	"embed"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/webrtc/v3"
)

//go:embed kvmpayload/ffs_hid.py kvmpayload/ndkvm_hid.sh kvmpayload/S99ndkvm
var kvmPayload embed.FS

const (
	kvmFifoPath   = "/tmp/kvm_fifo"
	kvmCmdPath    = "/tmp/kvm_cmd"
	kvmUDCPath    = "/sys/kernel/config/usb_gadget/g1/UDC"
	kvmRolePath   = "/sys/devices/platform/soc/usbc0/otg_role"
	kvmDaemonPath = "/usr/bin/ffs_hid.py"
	kvmInitPath   = "/usr/bin/ndkvm_hid.sh"
	kvmBootPath   = "/etc/init.d/S99ndkvm"

	kvmMouseStep = 120 // 单个 HID 报文最大 127，留点余量
	kvmMouseMax  = 12  // 一次命令最多拆成 12 个报文（约 1440px）
)

var (
	kvmMu      sync.Mutex
	kvmReady   bool
	kvmLastEr  string
	kvmArmed   atomic.Bool   // 安全阀：只有 WebApp 显式 kvm_enable 后才转键鼠指令
	kvmLastUse time.Time     // 最后一次输入时间（超时自动解除）
)

const kvmArmTimeout = 5 * time.Minute

func kvmReadFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func kvmFileMD5(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// kvmInstallFiles 把固件内置的板端文件写到板子（内容不同才覆盖），返回是否有文件被更新
func kvmInstallFiles() (bool, error) {
	type asset struct {
		src  string
		dst  string
		mode os.FileMode
	}
	changed := false
	items := []asset{
		{"kvmpayload/ffs_hid.py", kvmDaemonPath, 0644},
		{"kvmpayload/ndkvm_hid.sh", kvmInitPath, 0755},
		{"kvmpayload/S99ndkvm", kvmBootPath, 0755},
	}
	for _, it := range items {
		data, err := kvmPayload.ReadFile(it.src)
		if err != nil {
			return changed, fmt.Errorf("read %s: %w", it.src, err)
		}
		sum := md5.Sum(data)
		if kvmFileMD5(it.dst) == hex.EncodeToString(sum[:]) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(it.dst), 0755); err != nil {
			return changed, fmt.Errorf("mkdir for %s: %w", it.dst, err)
		}
		if err := os.WriteFile(it.dst, data, it.mode); err != nil {
			return changed, fmt.Errorf("write %s: %w", it.dst, err)
		}
		_ = os.Chmod(it.dst, it.mode)
		changed = true
		log.Printf("KVM: installed %s (%d bytes)", it.dst, len(data))
	}
	return changed, nil
}

// kvmKillDaemon 给正在跑的 HID 守护发 SIGTERM（不用 SIGKILL，避免 FunctionFS 死锁）
func kvmKillDaemon() {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, p := range procs {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + p.Name() + "/cmdline")
		if err != nil {
			continue
		}
		if !strings.Contains(string(cmdline), "ffs_hid.py") {
			continue
		}
		pid, _ := strconv.Atoi(p.Name())
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
			log.Printf("KVM: SIGTERM pid %d failed: %v", pid, err)
		} else {
			log.Printf("KVM: SIGTERM pid %d sent", pid)
		}
	}
}

// kvmRestartDaemon 换了守护文件后重建：解绑 → TERM → umount → reset 重绑
func kvmRestartDaemon() error {
	_ = os.WriteFile(kvmUDCPath, []byte("\n"), 0644)
	time.Sleep(1 * time.Second)
	kvmKillDaemon()
	time.Sleep(2 * time.Second)
	if err := syscall.Unmount("/dev/ffs-hid", 0); err != nil {
		log.Printf("KVM: umount /dev/ffs-hid: %v", err)
	}
	out, err := exec.Command("/bin/sh", kvmInitPath, "reset").CombinedOutput()
	if msg := strings.TrimSpace(string(out)); msg != "" {
		log.Printf("KVM: restart output: %s", msg)
	}
	if err != nil {
		return fmt.Errorf("ndkvm_hid.sh reset failed: %w", err)
	}
	if kvmReadFile(kvmUDCPath) == "" {
		return fmt.Errorf("UDC unbound after restart")
	}
	return nil
}

// kvmEnsureGadget 确保 configfs gadget 已绑上 UDC（未绑则跑一遍启动脚本）
func kvmEnsureGadget() error {
	if kvmReadFile(kvmUDCPath) != "" {
		return nil
	}
	if _, err := os.Stat(kvmInitPath); err != nil {
		return fmt.Errorf("init script missing: %w", err)
	}
	out, err := exec.Command("/bin/sh", kvmInitPath).CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if msg != "" {
		log.Printf("KVM: ndkvm_hid.sh output: %s", msg)
	}
	if err != nil {
		return fmt.Errorf("ndkvm_hid.sh failed: %w", err)
	}
	if kvmReadFile(kvmUDCPath) == "" {
		return fmt.Errorf("UDC still unbound after setup")
	}
	return nil
}

// kvmDaemonAlive 检查守护进程是否在跑（扫 /proc/*/cmdline）
func kvmDaemonAlive() bool {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, p := range procs {
		if !p.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + p.Name() + "/cmdline")
		if err != nil {
			continue
		}
		if strings.Contains(string(cmdline), "ffs_hid.py") {
			return true
		}
	}
	return false
}

// startKVMSetup 启动后异步准备 KVM（不阻塞主流程）
func startKVMSetup() {
	go func() {
		time.Sleep(8 * time.Second) // 等网络/串口等初始化完
		changed, err := kvmInstallFiles()
		if err != nil {
			kvmMu.Lock()
			kvmLastEr = err.Error()
			kvmMu.Unlock()
			log.Printf("KVM: install files failed: %v", err)
			return
		}
		if changed {
			// 板端文件被更新（例如刚换了固件），旧守护还在内存里跑旧代码，必须重启
			if err := kvmRestartDaemon(); err != nil {
				kvmMu.Lock()
				kvmLastEr = err.Error()
				kvmMu.Unlock()
				log.Printf("KVM: restart daemon failed: %v", err)
				return
			}
		} else if err := kvmEnsureGadget(); err != nil {
			kvmMu.Lock()
			kvmLastEr = err.Error()
			kvmMu.Unlock()
			log.Printf("KVM: ensure gadget failed: %v", err)
			return
		}
		kvmMu.Lock()
		kvmReady = true
		kvmLastEr = ""
		kvmMu.Unlock()
		log.Printf("KVM: ready, UDC=%s role=%s fiifo=%v daemon=%v",
			kvmReadFile(kvmUDCPath), kvmReadFile(kvmRolePath),
			kvmFileExists(kvmFifoPath), kvmDaemonAlive())
	}()
}

func kvmFileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// kvmSendLine 把一行命令送给守护。
// FIFO 用非阻塞只写打开：没有读者时立刻失败并回退到一次性命令文件，避免把固件线程挂死。
func kvmSendLine(line string) error {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	if f, err := os.OpenFile(kvmFifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_, werr := f.WriteString(line + "\n")
		f.Close()
		if werr == nil {
			return nil
		}
	} else if !os.IsNotExist(err) {
		// FIFO 存在但没读者（守护没起来）→ 走回退
	}
	return os.WriteFile(kvmCmdPath, []byte(line+"\n"), 0644)
}

func kvmKeyDown(code int) error {
	return kvmSendLine(fmt.Sprintf("keydown 0x%02X", code))
}

func kvmKeyTap(code int) error {
	return kvmSendLine(fmt.Sprintf("key 0x%02X", code))
}

func kvmKeyUp() error {
	return kvmSendLine("keyup")
}

func kvmSetMod(mod int) error {
	return kvmSendLine(fmt.Sprintf("mod 0x%02X", mod))
}

// kvmMouse 按 ±120 拆分位移（单个 HID 报文最大 127），并带按键位，支持按住拖动
func kvmMouse(dx, dy, wheel, buttons int) error {
	if absInt(dx) > kvmMouseStep*kvmMouseMax {
		return fmt.Errorf("dx too large: %d", dx)
	}
	if absInt(dy) > kvmMouseStep*kvmMouseMax {
		return fmt.Errorf("dy too large: %d", dy)
	}
	steps := 1
	if absInt(dx) > kvmMouseStep {
		steps = (absInt(dx) + kvmMouseStep - 1) / kvmMouseStep
	}
	if absInt(dy) > kvmMouseStep {
		s := (absInt(dy) + kvmMouseStep - 1) / kvmMouseStep
		if s > steps {
			steps = s
		}
	}
	remX, remY := dx, dy
	for i := 0; i < steps; i++ {
		left := steps - i
		sx := remX / left
		sy := remY / left
		remX -= sx
		remY -= sy
		w := 0
		if i == 0 {
			w = wheel // 滚轮只在第一个报文里发一次
		}
		if err := kvmSendLine(fmt.Sprintf("mousestate 0x%02X %d %d %d", buttons&0xFF, sx, sy, w)); err != nil {
			return err
		}
	}
	return nil
}

// kvmKeyboardReport 发完整键盘报文：修饰键 + 最多 6 个同时按下的键（组合键/大写必需）
func kvmKeyboardReport(mod int, keys []int) error {
	if len(keys) > 6 {
		keys = keys[:6]
	}
	fields := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		fields = append(fields, fmt.Sprintf("0x%02X", k&0xFF))
	}
	return kvmSendLine(fmt.Sprintf("report 0x%02X %s", mod&0xFF, strings.Join(fields, " ")))
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// kvmText 逐字符打字（守护每条 key 自带按下-抬起）；大写字母自动带 Shift
func kvmText(text string) error {
	for _, r := range text {
		ch := byte(r)
		upper := ch >= 'A' && ch <= 'Z'
		code, ok := kvmASCIIKeycode(ch)
		if !ok {
			continue
		}
		if upper {
			if err := kvmKeyboardReport(0x02, []int{code}); err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
			if err := kvmKeyboardReport(0, nil); err != nil {
				return err
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err := kvmSendLine(fmt.Sprintf("key 0x%02X", code)); err != nil {
			return err
		}
	}
	return nil
}

// kvmASCIIKeycode 仅支持可打印 ASCII + 常用控制符（HID usage, US 布局；大小写由上层发修饰键）
func kvmASCIIKeycode(ch byte) (int, bool) {
	switch {
	case ch >= 'a' && ch <= 'z':
		return 0x04 + int(ch-'a'), true
	case ch >= 'A' && ch <= 'Z':
		return 0x04 + int(ch-'A'), true
	case ch >= '1' && ch <= '9':
		return 0x1E + int(ch-'1'), true
	}
	switch ch {
	case '0':
		return 0x27, true
	case ' ':
		return 0x2C, true
	case '\n':
		return 0x28, true
	case '\t':
		return 0x2B, true
	case '-':
		return 0x2D, true
	case '_':
		return 0x2D, true
	case '=':
		return 0x2E, true
	case '+':
		return 0x2E, true
	case '[':
		return 0x2F, true
	case ']':
		return 0x30, true
	case '\\':
		return 0x31, true
	case ';':
		return 0x33, true
	case '\'':
		return 0x34, true
	case ',':
		return 0x36, true
	case '.':
		return 0x37, true
	case '/':
		return 0x38, true
	case '`':
		return 0x35, true
	}
	return 0, false
}

func kvmJSONInt(m map[string]interface{}, key string) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

func kvmJSONInts(v interface{}) []int {
	list, ok := v.([]interface{})
	if !ok {
		if s, ok := v.(string); ok {
			out := []int{}
			for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' }) {
				if n, err := strconv.Atoi(p); err == nil {
					out = append(out, n)
				}
			}
			return out
		}
		return nil
	}
	out := make([]int, 0, len(list))
	for _, item := range list {
		switch n := item.(type) {
		case float64:
			out = append(out, int(n))
		case int:
			out = append(out, n)
		}
	}
	return out
}

func kvmStatusMap() map[string]interface{} {
	return map[string]interface{}{
		"cmd":     "kvm_status",
		"ready":   kvmReady,
		"udc":     kvmReadFile(kvmUDCPath),
		"role":    kvmReadFile(kvmRolePath),
		"fifo":    kvmFileExists(kvmFifoPath),
		"daemon":  kvmDaemonAlive(),
		"armed":   kvmArmed.Load(),
		"usbhint": "PC 端应看到一个 HID 键盘 + 一个 HID 鼠标（VID 1209 / PID 4B4D）",
		"error":   kvmLastEr,
	}
}

// kvmProducesInput 判断该命令会不会真的往 PC 发键鼠报文
func kvmProducesInput(cmd string) bool {
	switch cmd {
	case "kvm_kbd", "kvm_key", "kvm_mod", "kvm_mouse", "kvm_click", "kvm_text", "kvm_raw":
		return true
	}
	return false
}

// kvmCheckArmed 安全阀：只有 WebApp 显式接管后才放行输入；闲置超时自动解除
func kvmCheckArmed() bool {
	if !kvmArmed.Load() {
		return false
	}
	if time.Since(kvmLastUse) > kvmArmTimeout {
		kvmArmed.Store(false)
		log.Println("KVM: auto disarm after idle timeout")
		return false
	}
	kvmLastUse = time.Now()
	return true
}

// handleKVMCommand 处理数据通道上的 kvm_* 命令；命中返回 true
func handleKVMCommand(message map[string]interface{}, dc *webrtc.DataChannel) bool {
	cmd, _ := message["cmd"].(string)
	if !strings.HasPrefix(cmd, "kvm") {
		return false
	}

	// 安全阀：未接管时丢弃所有输入指令，避免误打字/误移动鼠标
	if kvmProducesInput(cmd) && !kvmCheckArmed() {
		sendJSONToPC(dc, map[string]interface{}{
			"cmd":   "kvm_ack",
			"ok":    false,
			"error": "kvm not armed",
			"hint":  "先发 kvm_enable（WebApp 点“接管键鼠”）",
		})
		return true
	}

	switch cmd {
	case "kvm_enable":
		kvmArmed.Store(true)
		kvmLastUse = time.Now()
		log.Println("KVM: armed by WebApp")
		sendJSONToPC(dc, kvmStatusMap())
		return true

	case "kvm_disable":
		kvmArmed.Store(false)
		_ = kvmKeyUp()
		log.Println("KVM: disarmed by WebApp")
		sendJSONToPC(dc, map[string]interface{}{"cmd": "kvm_ack", "ok": true, "armed": false})
		return true

	case "kvm_status":
		sendJSONToPC(dc, kvmStatusMap())
		return true

	case "kvm_setup":
		changed, err := kvmInstallFiles()
		if err != nil {
			sendJSONToPC(dc, map[string]interface{}{"cmd": "kvm_ack", "ok": false, "error": err.Error()})
			return true
		}
		if changed {
			err = kvmRestartDaemon()
		} else {
			err = kvmEnsureGadget()
		}
		if err != nil {
			sendJSONToPC(dc, map[string]interface{}{"cmd": "kvm_ack", "ok": false, "error": err.Error()})
			return true
		}
		showOLEDLines("KVM", "HID READY", "WAIT PC", "")
		sendJSONToPC(dc, kvmStatusMap())
		return true

	case "kvm_kbd":
		mod := kvmJSONInt(message, "mod")
		keys := kvmJSONInts(message["keys"])
		if err := kvmKeyboardReport(mod, keys); err != nil {
			log.Printf("KVM: kbd report failed: %v", err)
		}
		return true

	case "kvm_key":
		code := kvmJSONInt(message, "code")
		if code <= 0 || code > 0xFF {
			sendJSONToPC(dc, map[string]interface{}{"cmd": "kvm_ack", "ok": false, "error": "bad code"})
			return true
		}
		down, hasDown := message["down"].(bool)
		var err error
		if hasDown && down {
			err = kvmKeyDown(code)
		} else if hasDown && !down {
			err = kvmKeyUp()
		} else {
			err = kvmKeyTap(code)
		}
		if err != nil {
			log.Printf("KVM: key %d failed: %v", code, err)
		}
		return true

	case "kvm_mod":
		if err := kvmSetMod(kvmJSONInt(message, "mod")); err != nil {
			log.Printf("KVM: mod failed: %v", err)
		}
		return true

	case "kvm_mouse":
		dx := kvmJSONInt(message, "dx")
		dy := kvmJSONInt(message, "dy")
		wheel := kvmJSONInt(message, "wheel")
		buttons := kvmJSONInt(message, "buttons")
		if dx == 0 && dy == 0 && wheel == 0 && buttons == 0 {
			return true
		}
		if err := kvmMouse(dx, dy, wheel, buttons); err != nil {
			log.Printf("KVM: mouse %d,%d failed: %v", dx, dy, err)
		}
		return true

	case "kvm_click":
		btn := kvmJSONInt(message, "buttons")
		if btn <= 0 {
			btn = 1
		}
		if err := kvmSendLine(fmt.Sprintf("click %d", btn)); err != nil {
			log.Printf("KVM: click failed: %v", err)
		}
		return true

	case "kvm_text":
		text, _ := message["text"].(string)
		if text == "" {
			return true
		}
		go func() {
			if err := kvmText(text); err != nil {
				log.Printf("KVM: text failed: %v", err)
			}
		}()
		return true

	case "kvm_raw":
		hexStr, _ := message["hex"].(string)
		hexStr = strings.ReplaceAll(hexStr, " ", "")
		if hexStr == "" {
			return true
		}
		if err := kvmSendLine("raw " + hexStr); err != nil {
			log.Printf("KVM: raw failed: %v", err)
		}
		return true

	case "kvm_release":
		kvmArmed.Store(false)
		if err := kvmKeyUp(); err != nil {
			log.Printf("KVM: release failed: %v", err)
		}
		sendJSONToPC(dc, map[string]interface{}{"cmd": "kvm_ack", "ok": true, "armed": false})
		return true
	}
	return false
}
