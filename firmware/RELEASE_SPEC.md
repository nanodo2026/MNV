# NanoDo 发布规格（Release Spec）

适用：NanoDo 盒子，全志 V851S，TinaLinux 4.9.191 armv7l
主程序：`/usr/bin/nd-v26bx`
本文所有脚本内容均取自板上实际运行文件，非设计稿。
编写日期：2026-11-24

---

## 1. 分层职责（每一层只做一件事）

| 层 | 文件 | 唯一职责 | 不做什么 |
|---|---|---|---|
| 音频底座 | `/etc/init.d/S02nanoaudio` | 常驻 PCM，消"咔"声 | 不碰业务、不播业务语音 |
| 开机提示音 | `/etc/init.d/S03audio` | 播 `startup.wav` / `shutdown.wav` | 不做音频链路管理 |
| WiFi 连接 | `/etc/init.d/S40network` | 用 `tdl_env.sh` 的凭据连 WiFi | 不做有线策略 |
| 有线优先 | `/etc/init.d/S41eth0` | eth0/wlan0 的地址与默认路由优先级 | 不播语音、不起主程序 |
| 联网判定 | `/etc/init.d/S45nanodo` | 等网络就绪 → 起主程序 | 不配网、不播语音 |
| 配网闸门 | `S90tdrtc` → `/home/nanodo-hotspot/onboard-launch.sh` | 没网才进配网；主程序死了拉起来 | 不播联网语音 |
| 主程序 | `/usr/bin/nd-v26bx` | MQTT、WebRTC 信令、OLED、`ready.wav`、`net-ready.wav` | 不做路由策略 |

原则：**联网语音只归主程序**。闸门脚本对语音零参与，避免同一句播两遍。

---

## 2. 启动时序（rcS 顺序）

```
S02nanoaudio    tinymix 开 LINEOUT/SPK/volume31
                python3 mkfifo /tmp/nanoaudio.pcm 与 .ctl
                setsid tinyplay.real /tmp/nanoaudio.pcm &   ← 常驻占 PCM（阻塞等写端）
                sleep 1
                setsid nanoaudio &                          ← 喂料器
                sleep 1
S03audio        tinyplay /home/res/audio/startup.wav &      ← 第一段语音（约 3.24 s）
S40network      chipid → /etc/chipid，由 md5 派生 MAC
                ETH_MAC=02:xx.. / WLAN_MAC=06:xx..
                source /etc/init.d/tdl_env.sh
                wifi_daemon → ifconfig wlan0 hw ether → wifi -o sta
                wifi -c "$WIFI_SSID" "$WIFI_PW"             ← 用保存的凭据连 WiFi
                ifconfig eth0 hw ether → eth0 up
                killall udhcpc; udhcpc -b -R -i eth0 &      ← 有线 DHCP
S41eth0         等 carrier（最多 5 s）
                carrier=1 且无 IP → udhcpc -i eth0 -t5 -T3
                拿到 IP → wired_up()：默认路由 eth0 metric100 / wlan0 metric200
                         ip route add 10.0.0.64/32 dev eth0
                         ip addr del <wlan0 的 IP>           ← 撤无线地址，防 WebRTC 走错路径
                拿不到 IP → 记 "cable present but no lease"，起 monitor
                无 carrier → 记 "no carrier, wifi only"，起 monitor
                monitor 每 10 s 复查，热插拔自动在有线/无线之间切换
S45nanodo       等 eth0 或 wlan0 有 IP，最多 25 秒（注释写 45，代码是 25）
                有 → 记 network-ok，pidof 判重后 setsid 起主程序（GOGC=50, GOMEMLIMIT=20MiB）
                无 → 记 no-network-after-25s -> hotspot gate，exit
S90tdrtc        /usr/bin/nd-mt
                ntpclient -s -h pool.ntp.org &
                HAS_MODULE=false 分支 → onboard-launch.sh
```

主程序内部顺序（`main.go`）：

```
1  日志 → /mnt/UDISK/nanodo-logs/nanodo.log
2  playAudio("/home/res/audio/ready.wav")     ← 第二段语音
3  playBootAnimationOnce()                     ← OLED 5 秒动画
4  playChipIDPageOnce()                        ← 整屏 ID=<chipid>，保持 8 秒
5  waitForNetwork(45s)  → BOOT: 阶段1
6  startNetworkTimeSync()                      ← NTP
7  startMQTTChannel(SN) → waitMQTTConnected(20s) → BOOT: 阶段2
8  startKVMSetup() → KVM: ready
9  signal.NewConnection() → RTC: Successfully connected ...     ← 详见第 8 节
```

以上 1–9 就是开机全部动作，到此结束。相机与推流不在开机流程内，另见第 9 节。

---

## 3. 联网优先级与判定

固定优先级（永久特性）：**eth0（有线 DHCP）→ 已保存 WiFi → 配网热点**。

### 3.1 三条路径

| 场景 | eth0 | wlan0 | 结果 |
|---|---|---|---|
| 插网线且 DHCP 可用 | 有 IP | 地址被撤 | 走有线，WiFi 只保留连接不占用地址 |
| 无网线 | carrier=0 | 有 IP | 走无线 |
| 都不通 | — | — | `S45` 25 秒超时 → `onboard-launch.sh` 开热点配网 |

### 3.2 S41eth0 的关键行为

- `GW=10.0.0.1`、`CAM=10.0.0.64` 为硬编码（摄像头直连路由）
- 判断"默认路由是否走 eth0"用 `ip route get 10.0.0.1` 取实际出口接口，**不能** grep `ip route` 输出——`dev` 与 `metric` 之间是两个空格，单空格匹配永远失败（2026-11-24 修过一次，曾导致 `eth0_boot.log` 涨到 2.87 MB）
- 有线在用时主动撤掉 wlan0 的 IPv4：WebRTC 会把 wlan0 地址也当 ICE 候选，一旦对端选中，视频就从 WiFi 出去（实测 wlan0 发 70 MB、eth0 只发 0.8 MB）
- 拔线后 wlan0 需要重新 DHCP，**恢复无线上网有 10~30 秒空窗**，这是上述策略的固有代价

### 3.3 S45nanodo 的判定

只判断"接口有没有 IPv4"，**不判断能不能出外网**。判定通过的条件：

- `eth0` 有 IP，或
- `wlan0` 有 IP 且不是 `192.168.5.1`（配网热点地址）

这就是已知边界：有线拿到 IP 但外网不通时，`S45` 会判"网络就绪"，不会主动切 WiFi。

---

## 4. 配网流程

触发条件：`S45` 25 秒内没有任何 IP → 主程序没起 → `S90tdrtc` 调 `onboard-launch.sh`。

`onboard-launch.sh` 闸门逻辑（2,746 B）：

```
1  /home/nanodo-hotspot/disable-hotspot 存在 → 起 nanodo-box.sh，退出
2  mkdir /tmp/nanodo-hotspot-launch.lock 抢锁，抢不到直接退出
3  pidof nd-v26bx 在跑 → 退出（语音与联网都归主程序）
4  有 IP 但主程序没跑（例如被 OOM 杀过）→ nanodo-box.sh 拉起，退出
5  确实没网 → GOMEMLIMIT=12MiB 循环跑：
     /home/nanodo-hotspot/nanodo-hotspot --speech --saved-wifi-wait 10s
     退出码 0 → 成功，跳出
     主程序起来了 → 跳出
     日志超 64 KB → 轮转成 .log.1
     否则 sleep 5 重试
6  跳出后 GOMEMLIMIT=18MiB，nanodo-box.sh 起主程序
```

配网程序行为：

| 阶段 | OLED 状态 | 语音 |
|---|---|---|
| `AP_SETUP_STATE startup` | 启动 | — |
| `AP_SETUP_STATE hotspot` | 热点已开 | `hotspot.wav` |
| `AP_SETUP_STATE connecting` | 正在连 | `connecting.wav` |
| 失败 | — | `failed.wav` |
| 成功 | `AP_SETUP_STATE ready` | `ready.wav` |

热点参数：`/home/nanodo-hotspot/config.json` = `{"ssid": "NanoDo-b01089", "password": "NanoDo2026"}`，SSID 后六位取 chipid 尾部。

配网成功后凭据写回：`/etc/init.d/tdl_env.sh` 的 `WIFI_SSID` / `WIFI_PW` 两个键（原子替换，其它内容原样保留）。写入实现见配网源码 `backend_linux.go`（路径常量 `/etc/init.d/tdl_env.sh`，备名 `tdl_env.sh.before`）与 `network.go`（只组装这两个键）。

---

## 5. 音频

### 5.1 文件清单 `/home/res/audio/`（全部 16 kHz / 单声道 / 16 bit）

| 文件 | 字节 | 时长 | 播放者 |
|---|---|---|---|
| `startup.wav` | 103,698 | 3.24 s | `S03audio` 开机 |
| `ready.wav` | 89,208 | 2.79 s | 主程序开场 |
| `net-ready.wav` | 138,406 | 4.32 s | 主程序信令连上后 |
| `connecting.wav` | 226,556 | 7.08 s | 配网 |
| `failed.wav` | 194,720 | 6.08 s | 配网失败 |
| `hotspot.wav` | 361,888 | 11.31 s | 配网热点已开 |
| `alarm.wav` | 124,132 | 3.88 s | 告警 |
| `detected-object.wav` | 60,364 | 1.89 s | 检测到目标 |
| `shutdown.wav` | 43,626 | 1.36 s | `S03audio stop` |

`/home/nanodo-hotspot/audio/` 另有配网程序自己用的五份（实测参数）：

| 文件 | 时长 | 备注 |
|---|---|---|
| `startup.wav` | 4.35 s | 从 `.orig` 恢复的完整版 |
| `ready.wav` | 4.32 s | 与主程序 `net-ready.wav` 同一素材 |
| `connecting.wav` | 7.08 s | |
| `failed.wav` | 6.08 s | |
| `hotspot.wav` | 11.31 s | |

同目录另存 `*.orig` 与 `*.silenced-20261109` 为历史备份，不参与播放。

### 5.2 播放链路（三件套，缺一不可）

```
调用方（S03audio / 主程序 playAudio / 配网 / shutdown）
        ↓ 执行 /usr/bin/tinyplay <wav>
/usr/bin/tinyplay            1,240 B shell 兼容层
        ↓ printf 'play <wav>' > /tmp/nanoaudio.ctl         (FIFO)
        ↓ 每 0.2 s 查 /tmp/nanoaudio.done 行数，等这条播完（最多 60 s）
/usr/bin/nanoaudio           1,441,944 B 喂料器
        ↓ 写 /tmp/nanoaudio.pcm                            (FIFO)
/usr/bin/tinyplay.real       17,816 B 原厂，常驻阻塞读 PCM
        ↓
ALSA codec（PCM 全程 state: RUNNING，owner_pid 恒为 tinyplay.real）
```

`tinyplay` 兼容层的三条降级：目标不是普通文件 / `/tmp/nanoaudio.ctl` 不是 FIFO / 没有 nanoaudio 进程 → 直接 `exec /usr/bin/tinyplay.real "$@"`。

### 5.3 铁律

1. `/usr/bin/tinyplay` 必须保持为 1,240 B 的 shell 兼容层，**禁止**改成 `exec tinyplay.real`
2. `/etc/init.d/S02nanoaudio` 必须留在 `init.d` 内，**禁止**移走
3. 备份 `S02nanoaudio` 一律移出 `/etc/init.d`，**禁止**用 `S*` 前缀命名（rcS 会执行）
4. 排查"没声音"时**不许先动播放链路**，先查调用方有没有调用
5. 新增任何播放调用一律走 `/usr/bin/tinyplay`，不允许直接调 `tinyplay.real`
6. 判"消咔声是否生效"看 `/tmp/nanoaudio.log`：`pcm fifo opened` 全程只能出现 **1 次**
7. 板上 `ffmpeg` 不能解码 wav（`Invalid data found`），转码只能在本机做

---

## 6. OLED（128×32，I2C）

### 6.1 常规状态页（4 行，每行 16 个 ASCII 字符）

渲染：`writeOLEDRowsLocked` → `oled.ShowString(row, 0, "%-16s")`，每 2 秒刷新一次。
`oledText` 把 32–126 之外的字符一律替换成 `?`，超过 16 字符截断。

| 行 | 内容 | 取值 |
|---|---|---|
| 0 | 网络 | `OFFLINE` / `LAN <ip>` / `WLAN <ip>` / `WLAN LV<n> <ip>` |
| 1 | 模式 | `MODE A`（A/B/C/D 四形态只差这个标签）；信令在线时为 `MODE A SIGNALING` |
| 2 | MQTT | `MQTT`（连上才显示，否则空） |
| 3 | RTC | `WEBRTC`；有视频源时 `WEBRTC <source>`；有数据活动时再追加 ` DATA`（保持 4 秒） |

`WLAN LV<n>` 的 `<n>` 是信号档位：`iw dev wlan0 link` 的 `signal:` 值（-90 ~ -45 dBm）每 5 dB 一档，映射 1–10。

第 0 行超过 16 字符（完整 IPv4 + WLAN 前缀放不下）时，每 2 秒在"接口名"和"完整 IP"之间轮播，**不截断地址**。

### 6.2 开机 chipid 整屏页

- 内容：`ID=<chipid>`，例如 `ID=287e1c9b01089`
- 字模：8 px（16 字符正好 128 px 满屏宽），垂直居中
- 保持 8 秒（`chipIDPageSeconds`），期间连接状态页不覆盖（`oledIDHoldUntil`）
- chipid 超 16 字符时折两行

### 6.3 开机动画

- 时长 5.0 秒，帧间隔 80 ms（约 62 帧）
- 风格文件 `/usr/local/bin/nanodo_boot_style`，内容 `1`–`6`；缺失或非法用默认 **6**
- 六种风格：

| 编号 | 画面 | 收尾 |
|---|---|---|
| 1 | 斯坦福：棕榈大道透视推进、胡佛塔升起、云层飞鸟 | 出字标 |
| 2 | 芯片晶圆：die 一点亮、电路走线依次点亮 | 芯片里长出 nanodo 的脸 |
| 3 | 火箭发射：点火抖动、升空速度线、横向光条曲速跃迁 | 落到字标 |
| 4 | 环形园区：圆环自转画出来、光点绕行 | 收缩成 nanodo 里的 o，`NANODO` 字标 |
| 5 | 101 大道：高速透视、车流虚线飞驰、路灯与山谷剪影 | 出字标 |
| 6 | AI 大写字母 + 一双机器人眼睛（默认） | — |

调试：`nd-v26bx bootanim` 只重播一遍动画后退出，不起常驻功能。

---

## 7. MQTT

### 7.1 配置 `/usr/local/bin/mqtt.json`

```json
{
  "enabled": true,
  "broker": "ssl://54.176.172.85:8883",
  "username": "device-287e1c9b01089",
  "passwordFile": "/usr/local/bin/private/mqtt.password",
  "caFile": "/usr/local/bin/private/mqtt-ca.pem",
  "telemetrySeconds": 10,
  "socketPath": "/tmp/nanodo-mqtt/events.sock",
  "motion": { "enabled": false, "thresholdPercent": 10 }
}
```

可用环境变量 `NANODO_MQTT_CONFIG` 覆盖配置路径。

### 7.2 Topic 结构

统一前缀：`nanodo/v1/devices/<id>/<suffix>`

| suffix | 方向 | 说明 |
|---|---|---|
| `commands` | 订阅，QoS 1 | 下行命令，带 `id` 去重 |
| `state` | 发布 / LWT | 状态快照 + 遗嘱消息（QoS 1，retained） |
| `acks` | 发布 | `command_ack`，含 `commandId` / `commandType` / `status` |
| 事件 kind | 发布 | 由 `PublishMQTTEvent(kind, data)` 触发 |

命��类型至少包含 `request_status` 与 `ping`。

### 7.3 运行机制

- 启动：`startMQTTChannel(SN)`，`snapshot()` 上报 uptime、各接口 IP、信号在线、WebRTC 连接、固件标识、右按键状态、可选 motion 状态
- 重连：初始化失败 30 秒重试；会话结束 5 秒重试；永不终止主流程
- 事件入口：`/tmp/nanodo-mqtt/events.sock`，**仅本机 Unix socket**（目录 0700、socket 0600），只接受上报不接受命令，单行 ≤ 8 KB，2 秒超时，全流程无 shell 执行
- 遥测：`telemetrySeconds` 10 秒
- 运动检测：`motion.enabled=false`（当前关闭，闭合时会起 `ffmpeg`，与视频传输互斥）

---

## 8. WebRTC 信令

- 地址：`cf.SURL`，当前 `ws://54.176.172.85:3000/signaling`
- 房间：`<chipid>.rtc`，例如 `287e1c9b01089.rtc`
- 鉴权：`SignalingKey = I2XKVpRsysWXmXewMfcqvpd4-RPpUzvRTNc4MepLkw1D3Gxy`
- 建立：`signal.NewConnection(url, room, opts, verbose, false)`

回调与 OLED 对应：

| 回调 | 动作 | OLED |
|---|---|---|
| `OnOpen` | `mqttSignalOnline=true`，建 `DC4WX` 数据通道 | `SIGNAL ONLINE / PREPARE DATA CH` → `SIGNAL ONLINE / WAIT APP` |
| `OnDataChannel` | PC 侧建通道，`setActiveDC` | `PC CONNECT / DATA CH <label> / WAIT CMD` |
| 通道 `OnOpen` | 激活、`otaStatus(dc)` | `PC CONNECT / DATA CH OPEN / WAIT CMD` |
| `OnConnect` | `mqttAppConnected=true`，允许视频 | `APP CONNECTED / WAIT CMD` |
| 断开 | 重连状态机 | `RTC DISCONNECT <reason> / WAIT RECONNECT` |

消息入口统一走 `handleMessage(msg.Data, port, pwm9, dc)`。
断线重连不退出进程（日志：`ICE is disconnected, keep program running and reconnect signal`）。

---

## 9. 视频链路（按需启动，与冷启动无关）

**冷启动流程（第 2 节）里没有任何相机动作。** 开机全程不碰 MIPI、不碰 `tdl_mipi`、不碰 ffmpeg，`ps` 里只有三样：

```
tinyplay.real /tmp/nanoaudio.pcm    nanoaudio    nd-v26bx
```

视频要等 WebApp 下发命令才拉起来，与开机时序是两套独立的东西：

| 命令 | 作用 | 实际动作 |
|---|---|---|
| `start_mipi` / `open_mipi` / `connect_mipi` | 用本机 MIPI 相机 | `exec.Command("tdl_mipi", "start")` |
| `start_rtsp` / `open_rtsp` / `connect_rtsp` | 连指定 `url` 的外部相机 | `startRTSPVideoToWebRTC(url, "RTSP", …)` |
| `scan_rtsp` / `search_rtsp` / `discover_rtsp` | 扫描局域网相机 | `scanRTSPCameras()` → `sendRTSPListToPC` |
| `stop_rtsp` / `close_rtsp` | 停当前流 | `stopRTSPStream()` |

`start_mipi` 这条的关键约定：

- **只由 WebApp 命令触发**，源码注释原文 `MIPI is deliberately started only by this WebApp command`。启动前先把 `videoTransportActive` 置 true 抢占发布权——视频传输与运动检测在这台机器上互斥。
- `tdl_mipi start` 是**控制命令**，不是常驻进程。它下发启动指令后立即退出（实测 `19:26:47.164 launched pid=1641` → `19:26:47.212 process exited`，48 ms）。日志里那句 `tdl_mipi process exited` 是这个包装进程被 `cmd.Wait()` 收割，**不代表推流结束**。
- 真正提供流的是 `tdl_mipi` 服务起的本地 RTSP 端点 `rtsp://127.0.0.1/live`（554）。主程序用 `connectMIPIRTSPWhenReady` 探到 554 可连才拉流，最多 20 轮、每轮 300 ms；期间若 DataChannel 不是 Open 就直接放弃，不空转。
- **`stop_rtsp` 只停 RTSP 客户端，不停 `tdl_mipi`**。源码注释 `Do not stop tdl_mipi here. The MIPI service remains available so a subsequent "Start MIPI + Connect" can reconnect`。第二次点视频不用重开相机。
- 断电、重启后这些状态全部清零，相机不会自己再起来。

链路本身：`tdl_mipi` 出 `rtsp://127.0.0.1/live` → `gortsplib` 拉流解 H.264 → 帧入 32 深队列 → 独立 goroutine `videoTrack.WriteSample` → WebRTC。**全程不经 ffmpeg。**

实测时间线（2026-11-24，开机后 2 分 39 秒才点视频）：

```
19:24:08.334  开机完成，信令连上            ← 此时无任何相机进程
19:26:47.164  MIPI: tdl_mipi start command launched, pid=1641
19:26:47.212  MIPI: tdl_mipi process exited
19:26:49.685  MIPI: local RTSP endpoint is ready
19:26:50.303  VIDEO: Connecting to RTSP server at rtsp://127.0.0.1/live
19:26:50.572  VIDEO: RTSP streaming started
19:27:40.558  VIDEO: stopping RTSP stream...
```

---

## 10. 实测验收（2026-11-24）

| 场景 | 关键证据 | 结果 |
|---|---|---|
| 有线冷启动 | `S45 network-ok eth0=10.0.0.106 waited=0s`，三段语音齐全，MQTT 1.0 s，信令连上，`KVM: ready` | 通过 |
| 无网线冷启动 | `S45 t=20.11 network-ok wlan0=10.0.0.18 waited=0s`，不进配网 | 通过 |
| 配网（凭据写错） | `S45 t=45.53 no-network-after-25s -> hotspot gate` → `AP_SETUP_STATE startup/hotspot/connecting` → `wifi: saved; connected at 10.0.0.18` → `ready` | 通过 |
| 配网后重启 | `S45 t=19.95 network-ok wlan0=10.0.0.18 waited=0s`，`pidof nanodo-hotspot` 为空，hotspot 日志零新增 | 通过（持久化成立） |
| 有线连着但拿不到 IP | `S41eth0: cable present but no lease 32.17` → `S45 network-ok wlan0=10.0.0.18`，上层全通 | 通过 |

每次冷启动均满足：`pcm fifo opened` 只 1 次、无 ffmpeg、无新 OOM、`hotspot` 进程在正常场景为空。

### 10.1 MIPI 长稳验收（`935b713a` / `d5fc5bfb` 两版，2026-11-24）

用户侧结论：**MIPI 连续两小时工作正常，验收合格。**

自动化跟踪（60 轮，每 60 秒一轮，跨度约 1 小时 6 分，其中含 RTSP 相机与 MIPI 的多次互切）：

| 指标 | 实测 |
| --- | --- |
| 掉线／重连次数 | **0**（`ended unexpectedly`、`recovery attempt`、`describe failed`、`tdl_mipi process exited` 全程零出现） |
| `554` 连接 | 54 轮 `ESTAB=1`，5 轮 `0`（均为切换瞬间采样，下一次即恢复） |
| 日志新增 | `20:59:30 RTSP streaming started` 之后连续约 49 分钟**无任何新日志** |
| `MemAvailable` | 11,876 – 27,536 kB（区间高点是冷启动早期未起相机时），稳态 12.4 MB |
| 蓝灯 | 每轮采样均为 0/1 交替（`1 0 1 0 1`、`0 1 0 1 0` 等），全程闪 = 信令在线 |

关键修复的有效性证据：`20:59:11 stop_rtsp` / `20:59:26 start_mipi` 两次切换都先打印了 `MIPI: stopping tdl_mipi`，且这次切换**没有新增** `[VIN_ERR]buffer count is invalid`——只有 VIN 初始化（上电 55 s、首次启动 112 s）才会出现该行。

---

## 11. 文件与日志索引

启动脚本（`/etc/init.d/`）

```
S02nanoaudio   1,586 B   音频底座（PCM 常驻）
S03audio         942 B   开机/关机提示音
S40network     2,766 B   WiFi 连接 + MAC 派生 + eth0 DHCP
S41eth0        3,528 B   有线优先 + 热插拔 monitor
S45nanodo      1,699 B   联网判定 + 起主程序
S90tdrtc         419 B   NTP + 配网闸门入口
tdl_env.sh       299 B   WiFi 凭据（唯一来源）
```

配网程序（`/home/nanodo-hotspot/`）

```
nanodo-hotspot              9,944,114 B  配网主程序
onboard-launch.sh           2,746 B      闸门
config.json                    51 B      热点 SSID/密码
audio/                                   配网语音五件套
private/
```

主程序与音频工具（`/usr/bin/`、`/usr/local/bin/`）

```
/usr/bin/nd-v26bx          主程序（OTA 唯一入口）
/usr/bin/nanodo-box.sh     1,300 B  兜底拉起
/usr/bin/tinyplay          1,240 B  兼容层（必须保留）
/usr/bin/tinyplay.real     17,816 B 原厂
/usr/bin/nanoaudio         1,441,944 B 喂料器
/usr/local/bin/mqtt.json   349 B    MQTT 配置
/usr/local/bin/nanodo_boot_style   开机动画风格 1–6
/etc/chipid                设备序列号来源
```

日志

```
/mnt/UDISK/nanodo-logs/nanodo.log           主程序（含 BOOT/MQTT/RTC/KVM）
/mnt/UDISK/nanodo-logs/boot_marks.log       S45 判定记录
/mnt/UDISK/nanodo-logs/eth0_boot.log        S41eth0 有线/无线切换
/tmp/nanoaudio.log                          PCM 打开与逐条播放
/tmp/nanoaudio.done                         播放完成标记
/tmp/nanodo-hotspot.log                     配网状态机
/tmp/nanodo-hotspot-launch.log              闸门
/tmp/ndapp.log                              主程序 stdout
```

---

## 12. 已知问题

1. **配网程序没有生成 `tdl_env.sh.before`**：日志有 `wifi: saved`、凭据确实写回，但代码里声明的自动备份没有落盘。用户配错密码时没有"配网前"版本可回滚。
2. **`S45` 只看 IP 不看外网**：有线拿到 IP 但外网不通时，会判"网络就绪"而不启动 WiFi。如需覆盖，须在判定里加一次可达性探测（例如 ping 网关或 AWS），并明确超时预算。
3. **拔线后无线恢复有 10~30 秒空窗**：`wired_up()` 撤 wlan0 地址的代价，属有意取舍。
4. **`S45` 等待上限 25 秒**（注释写 45）：wlan DHCP 慢于 25 秒会误判进配网。
5. **运行中掉网不会自动转配网**：`onboard-launch.sh` 见到主程序在跑就 `exit 0`。
6. **~~netvoice 版未回收源码~~ → 已对齐（2026-11-24 收口）**：`main.go` 已在 `waitForNetwork(45s)` 的**成功分支**、紧随 `BOOT: 阶段1 网络已就绪` 日志之后补入 `playAudio("/home/res/audio/net-ready.wav")`——只在网络确认就绪时播，离线进配网时不播。定位依据是 `nanodo.log` 的一次完整启动：`NET: 网络就绪`(29.914) → `BOOT: 阶段1`(29.917) → `TIME: syncing`(29.919) → `BOOT: 阶段2 MQTT`(30.939)，而 `播放音频: net-ready.wav` 在 34.722 打印（该日志由 `playAudio` 在 `cmd.Run()` 返回后才打，减去素材 4.32 s 得起始时刻 30.4，正落在阶段1 与阶段2 之间）。校验：`gofmt -l` 无差异，`GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build` 通过，产物 15,653,844 B 且二进制内含 `/home/res/audio/net-ready.wav` 常量。板上 `/usr/bin/nd-v26bx`（15,645,598 B、md5 `b490257c533c1aa74f55cec3901e64b6`）行为与源码一致；旧版备份 `/usr/bin/nd-v26bx.bak-before-netvoice-20261124`（15,645,578 B、md5 `b6170a4ad295cd04440814dbb74eaa00`）保留，可一键回退。**部署记录（2026-11-24 18:40）**：源码编译产物（15,653,844 B、md5 `6ddc7d3fa18c2feb70fe661b5499a833`）经 `/mnt/UDISK` 中转、逐级 md5 校验、`sync` 落盘后原子替换 `/usr/bin/nd-v26bx`；旧版（15,645,598 B、md5 `b490257c...`）存为 `/usr/bin/nd-v26bx.bak-srcalign-20261124.before`，可一键回退。继电器冷启动复测（eth0 有线、交换机在线）：`NET: 网络就绪 eth0=10.0.0.106`(18:41:57.767) → `BOOT: 阶段1 网络已就绪`(57.770) → net-ready 起播 57.77、完成日志 18:42:02.402，nanoaudio 同步 `queued 18:41:57 / done 18:42:02`，**起播与源码插入点相差 3 ms**；同轮 `BOOT: 阶段2 MQTT 已连接（1.0 秒）`、信令 `Successfully connected`(18:42:02.126)、`SSH: eth0 IP = 10.0.0.106`、`pidof nanodo-hotspot` 为空——有线优先路径正常，未误起配网热点。
7. **OTA 仍为 `state=staged`**（`nd-v26bx-videorec2-20261118`），无 rollback 入口。
8. **MIPI 内存额度**：`CommitLimit` 27,904 kB，`tinyvisionIpcV1` 约需 19 MB 虚拟内存，余量不足时会被 ENOMEM 拒绝。两条候选方案（降主程序承诺占用 / `vm.overcommit_memory=1`）尚未拍板。
9. **~~信令灯 goroutine 不会退出~~ → 已修（2026-11-24）**：原 `blinkConnLED()` 是 `for {}` 死循环，`ledticker.Stop()` 之后 goroutine 永久阻塞在 `<-c.ledticker.C` 上，每断线重连一次泄漏一个。现改为 `signal/led.go` 里唯一的 `ledLoop()`：常亮／熄灭写完一次即阻塞在 channel 上，只有闪烁态才进 200 ms 循环，收到新状态立即退出，**不再有泄漏，也不再有空转**。
10. **~~信令灯缺少 nil 保护~~ → 已修（2026-11-24）**：`ledLoop()` 里 `gpioreg.ByName(ledGPIO)` 返回 nil 时直接放弃后续所有操作，主程序不会因 224 号脚被占用而 panic。
11. **`MIPI: capture service is not alive after start` 可能误报**：`tdl_mipi start` 脚本 100 ms 左右就 exit，紧跟其后的 `pidof tinyvisionIpcV1` 有概率抢在相机进程起来之前执行（实测 20:39:24 报过一次，而 20:59:28 那次未报）。影响是会把 `videoTransportActive` 错误置回 false，可能让运动检测去抢同一路 554 源。修法：把该校验延后 2 秒再查，或直接删掉（`connectMIPIRTSPWhenReady` 已经能兜住未就绪的情况）。**尚未改，等确认。**
12. **`[VIN_ERR]buffer count is invalid, set to 3` 属启动固有日志**：2026-11-24 冷启动实测出现在上电后 55 s（那时还没有任何相机进程）和 112 s（首次 `tdl_mipi start`）。真正干净的 stop → start 切换（20:59:11 → 20:59:28）**没有新增该行**，所以它标记的是 VIN 初始化而非切换脏状态。

---

## 13. 蓝色 LED（链路状态灯，GPIO 224）

板正面那颗蓝色贴片 LED 是**链路状态指示**：把「外网通不通」和「信令连没连上」两层信息压进一个引脚，三档单调递进。跟 MQTT、相机无关。

### 13.1 三档定义

| 外观 | 含义 | 代码条件 |
| --- | --- | --- |
| **不亮**（`value=0`） | 外网不通：网线没插 / WiFi 没关联 / 拨号失败 | `SetLED(signal.LEDOff)` |
| **常亮**（`value=1`） | 外网通，但信令（WebSocket）还没连上 | `SetLED(signal.LEDSolid)` |
| **闪**（200 ms 翻转 ≈ 2.5 Hz） | 信令已连，全链路可用 | `SetLED(signal.LEDBlink)` |

"常亮"这一档是 2026-11-24 新加的，价值在于**把「网络问题」和「信令问题」分开**：原先只有"不亮／闪"两态，`signaling off` 时灯不亮，看不出到底是网线没通还是信令没拨上；现在灯亮着不闪，就说明网络完好、问题在信令。

档位由 `main.go` 的 `refreshLED()` 单点决定：

```go
switch {
case mqttSignalOnline.Load():   // 信令已连 → 闪（最高优先）
    signal.SetLED(signal.LEDBlink)
case internetUp.Load():         // 仅外网可达 → 常亮
    signal.SetLED(signal.LEDSolid)
default:                        // 都不通 → 不亮
    signal.SetLED(signal.LEDOff)
}
```

调用点只有三处：`OnOpen`（信令连上）、`OnDisconnect`（信令断开）、外网探测 goroutine（状态翻转时）。

### 13.2 代码位置与实现

- 控制引脚：**GPIO 224**，板端为 `/sys/class/gpio/gpio224/{direction,value}`，`direction=out`。
- **唯一控制点**：`signal/led.go`。全仓库只有这一个 goroutine 写这个引脚。
  - 常量 `ledGPIO = "224"`，用 periph.io `gpioreg.ByName` 取脚（源码里搜不到 `/sys/class/gpio` 字符串，periph 内部完成 export 并持有 fd）。
  - `SetLED(state)` 非阻塞、可并发，通过容量为 1 的 channel 投递目标状态（只保留最新值，不堆积）。
  - `ledLoop()` 是事件驱动：常亮和熄灭是「写一次然后阻塞在 channel 上」，**不产生任何定时唤醒和 sysfs 写入**；只有 `LEDBlink` 期间才按 200 ms 翻转。整块开销约一个 channel 加一个 ticker，几十 KiB，对 55 MB 的板子可忽略。
  - `gpioreg.ByName` 返回 nil 时（引脚被占用或未导出）直接放弃，不会 panic。
- 外网探测在 `main.go`：
  - `internetTarget()` 从 `cf.SURL` 解析 `host:port`，失败退回 `54.176.172.85:3000`。
  - `probeInternet()` 先连信令服，失败再退 `8.8.8.8:53`，两者都连不上才判离线。每次只建一个短连接、成功即关，不留常驻 socket。
  - 探测 goroutine 每 **30 秒**一次，只在 `internetUp` 真的翻转时才刷灯并打日志（`LED: 外网状态 true -> false`）。
- 信令侧：`signal/connection.go` 在 `signaling()` 里 `SetLED(LEDBlink)`，在 `Disconnect()` 里 `SetLED(LEDOff)`（后者只是先归零，紧接着 `OnDisconnect` 里的 `refreshLED()` 会按外网状态重判，所以掉信令但网络正常时会稳定落到"常亮"）。

### 13.3 现场核对方法

```sh
# 当前电平，0 = 不亮，1 = 亮
cat /sys/class/gpio/gpio224/value

# 采样 6 秒看是否在闪（每 1 秒一次；闪 = 读到 0/1 交替）
for i in 1 2 3 4 5 6; do printf '%s' $(cat /sys/class/gpio/gpio224/value); sleep 1; done; echo

# 谁在写它（正常应是主程序 nd-v26bx）
for p in $(ls /proc | grep -E '^[0-9]+$'); do ls -l /proc/$p/fd 2>/dev/null | grep -q gpio224 && echo "pid=$p"; done
```

板上 `/sys/class/leds/` 目录不存在，没有内核 LED trigger 参与，全部由用户态主程序驱动——已实测确认（持有 `gpio224/value` fd 的唯一进程就是 `nd-v26bx`）。

**测量陷阱**：必须带 ≥1 秒间隔采样。连续快读只会取到同一瞬间的值，会误判成"不亮"（busybox 的 `sleep` 不认小数，`sleep 0.3` 直接报错跳过）。

### 13.4 实测（2026-11-24，`d5fc5bfb` 版冷启动）

```
20:57:57 OLED 开机动画开始
20:58:00 播放 ready.wav
20:58:02 BOOT: 阶段1 网络已就绪
20:58:03 BOOT: 阶段2 MQTT 已连接（1.0 秒）
20:58:07 播放 net-ready.wav / 信令 Successfully connected
20:58:08 LED: 外网探测初始 true（目标 54.176.172.85:3000）
```

冷启动后间隔 1 秒采样得 `1 0 1 0 1`，切换一轮 RTSP／MIPI 后再采得 `0 1 0 1 0 1`，均为**闪** = 信令在线。`MemAvailable` 12.4 MB、`Slab` 6.8 MB，与加这一档之前（12.1 MB / 6.8 MB）持平，**新逻辑没有多占内存**。

