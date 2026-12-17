# NanoDo 开机与联网链路（权威说明）

> 最后校验：2026-11-24，1 号板（10.0.0.106）两次冷启动验证通过，用户现场确认
> 「OLED 显示对、LAN 联网、三段语音都听得对」。

---

## 1. 每层只做一件事（职责边界）

这条链路历史上最大的问题不是能力不够，而是**职责互相踩**：多个脚本各自判断「网络好了没」
「程序起来没」，判断口径还不一致，于是互相撤销对方的工作、反复重启同一个进程。

现在固定为单向、无重叠：

| 脚本 | 唯一职责 | 明确不做什么 |
|---|---|---|
| `S02nanoaudio` | PCM 常驻，PCM 只打开一次（消咔声），详见 `AUDIO_CHAIN.md` | 不判断网络、不起业务 |
| `S41eth0` | eth0/wlan0 的地址与默认路由优先级（eth0 metric 100 / wlan0 metric 200），有线在用时撤掉 wlan0 的 IPv4 | 不起程序、不判定「联网成功」、不播语音 |
| `S45nanodo` | 唯一的联网判定（等 eth0/wlan0 有 IP，最多 25 秒），起主程序 `nd-v26bx` | 不做路由策略、不做配网 |
| 主程序 `nd-v26bx` | MQTT、WebRTC 信令、OLED、播放 `ready.wav` 与 `net-ready.wav` | 不做路由策略 |
| `S90tdrtc` → `onboard-launch.sh` | 主程序没起来时才进配网；主程序被 OOM 杀掉后把它拉回来 | **不播任何语音**（语音归主程序与配网程序） |
| `nanodo-hotspot` | 配网流程（热点 → 网页配网 → 语音引导 → 写配置 → 退出 0） | 不做有线/无线路由 |

联网优先级是永久特性：**eth0（DHCP client）→ 已存 WiFi → 配网热点**。

---

## 2. 正常开机时序（2026-11-24 实测，有线场景）

```
上电
 11 s   S02nanoaudio 起：mkfifo → tinyplay.real 占住 PCM → nanoaudio 喂料
 12 s   播 startup.wav
 14 s   eth0 Link Up 100Mbps
 18.5 s eth0 拿到 10.0.0.106，撤掉 wlan0 的 10.0.0.18（wired only）
 18.66 s S45 判 network-ok，起 nd-v26bx
 21.9 s OLED 开机动画开始
 20.3 s SSH 22 可达
 ~16:40:03 播 ready.wav（2.79 s）
 ~16:40:04.9 动画结束 → chipid 页 → NET: 网络就绪
 ~16:40:05.0 NTP 同步成功
 ~16:40:05.95 BOOT: 阶段2 MQTT 已连接（1.0 秒）
 ~16:40:09 播完 net-ready.wav（4.32 s）
 ~16:40:10.5 信令连上 ws://54.176.172.85:3000/signaling，room 287e1c9b01089.rtc
 ~16:40:13.9 KVM: ready
```

`S90tdrtc` 起 `onboard-launch.sh` 后，它检测到主程序在跑，直接 `exit 0`，
不产生任何日志、不重启任何进程。

### 2.1 无网线冷启动（走 WiFi，2026-11-24 实测）

网线保持拔掉、继电器断电 32 秒后上电：

```
 13 s   S02nanoaudio 起，播 startup.wav
 19.99 s S41eth0 判定 no carrier，进 wifi only 模式
 20.06 s S45 开始等 IP
 20.11 s S45 判 network-ok，wlan0=10.0.0.18（等待 0 秒）
 ~16:45:50 播 ready.wav（2.79 s）
 ~16:45:55 NTP 同步 + MQTT 已连接（1.0 秒）
 ~16:45:55 播 net-ready.wav（4.32 s）
 ~16:45:59.45 信令连上 room 287e1c9b01089.rtc
 ~16:46:04.1 KVM: ready
```

关键判据：

```
carrier_eth0 = 0
wlan0_ip     = 10.0.0.18
gwdev        = wlan0
pidof nanodo-hotspot  -> 空（没有进配网）
```

即：**只要 eth0 或 wlan0 任一拿到非热点 IPv4，就不进配网**，配网只在两者都拿不到时才启动。
这一条同时验证了 lan → wlan → 配网 三档优先级的正确性。

### 2.2 拔网线后切 WiFi 为什么需要 10～30 秒

`S41eth0` 在有线在用时会执行 `ip addr del <wlan0 的 IP> dev wlan0`。这不是为了省事，
而是必须这样：否则 WebRTC 会把 wlan0 的地址也当成 ICE 候选，对端一旦选中它，视频就从
WiFi 出去（实测 wlan0 发 70 MB 而 eth0 只发 0.8 MB），画面立刻卡顿。

代价是：拔线后 wlan0 需要重新走 `udhcpc` 拿租约，这段时间内它没有 IPv4，
以旧地址去连会失败。这是**有意的取舍**——有线优先保证视频链路质量，
无线接管慢十几秒可以接受。若将来要缩短，方向是保留 IP 只降 metric，
但那样就必须在 WebRTC 侧显式排除 wlan0 候选，属于另一个议题。

---

## 3. 2026-11-24 修掉的两个脚本 bug

### 3.1 `S41eth0` 第 52 行（会拖垮整板）

原判断：

```sh
elif ! ip route 2>/dev/null | grep -q "default via $GW dev $IF metric 100"; then
```

`ip route` 的实际输出是：

```
default via 10.0.0.1 dev eth0  metric 100
```

`dev eth0` 与 `metric` 之间是**两个空格**，单空格模式永远匹配不上。于是每 10 秒都判定
「默认路由丢了」，走进 `wired_up()` 重写路由 + 追加一行日志。开机 263,197 秒的机器上
跑了约 26,000 轮，`eth0_boot.log` 涨到 **2.87 MB 并持续增长**，同一份路由每 10 秒被重写一次。

第 60 行针对 wlan0 的判断是同样的写法、同样的错。

修法：改用「去网关实际走哪个接口」来判断，不依赖空格数量（两处都改了）：

```sh
route_dev() { ip route get $GW 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p'; }

elif [ "$(route_dev)" != "$IF" ]; then      # 有线分支
if   [ "$(route_dev)" != "wlan0" ]; then    # 无线分支
```

修后实测：93 秒内 `eth0_boot.log` 只增加 118 字节（就是启动那三行），**零重复写入**。

### 3.2 `onboard-launch.sh` 三处

| 位置 | 原写法 | 问题 | 修法 |
|---|---|---|---|
| 第 15 行 | `pidof nd-v26bx-smb-kvm-test` | 程序早已改名 `nd-v26bx`，永远匹配不上 | `pidof nd-v26bx` |
| 第 16 行 | `pidof tinyvisionIpcV1` | motion 关闭后没有该进程，判断恒假 | 删除 |
| 第 31 行 | `wc -c </tmp/nanodo-hotspot.log` | busybox **未编译 wc**，报 `wc: not found` + `sh: out of range` | `ls -l \| awk '{print $5}'` |

这三处叠加的后果：判重永远失败 → `while` 循环每 5 秒重启一次 `nanodo-hotspot`，
每次都设 `GOMEMLIMIT=12MiB`。在 55 MB 内存的板子上，这等于每 5 秒往内存里砸一个 Go 进程，
是主程序 `nd-v26bx` 被 OOM killer 杀掉的直接推手（那次 `anon-rss` 只有 2,624 kB 却仍被杀，
说明压力来自并发启动的瞬时峰值，不是主程序本身泄漏）。

修后实测：`/tmp/nanodo-hotspot-launch.log` 与 `/tmp/nanodo-hotspot.log` **全空**，
`onboard-launch.sh` 起来后立即 `exit 0`。

### 3.3 联网语音为什么不响（根因，与音频链路无关）

1. 主程序联网后原本没有任何播 `net-ready.wav` 的语句（只在开机动画前播 `ready.wav`）；
2. 配网程序 `nanodo-hotspot --speech` 有完整语音状态机，但有线场景下它一启动就因
   `normal application is already running` 返回，走不到 `ready` 状态。

即：不是播不出来，是没人让它播。现在由主程序在联网/信令阶段播 `net-ready.wav`，
`onboard-launch.sh` 对语音零参与 —— 避免同一句话播两遍。

---

## 4. 已知行为：554 是「按需」启动

冷启动后 `554` 端口**不会**一直 LISTEN，`tinyvisionIpcV1` 也不会常驻。日志会显示：

```
RTC: no up computer yet.
```

这是设计：没有 WebRTC 对端连接时不起 MIPI 采集，把内存留给系统。
对端连上后才拉起采集与 RTSP。所以「554 没开」不等于故障，判断要看是否有对端在连。

> 例外：motion 动态检测开启时，ffmpeg 会周期性重启采集，此时 554 可能被短时占用。
> 2026-11-24 起 `/usr/local/bin/mqtt.json` 的 `motion.enabled` 为 `false`。

---

## 5. 验收清单（冷启动逐项核对）

```sh
# 1 地址与路由
ip -4 addr show eth0 | sed -n 's/.*inet \([0-9.]*\).*/eth0=\1/p'   # 期望 10.0.0.106
ip route get 10.0.0.1                                              # 期望 dev eth0
ip -4 addr show wlan0                                              # 期望无 IPv4

# 2 音频链路（详见 AUDIO_CHAIN.md）
ps | grep -E 'nanoaudio|tinyplay'                                  # 期望两进程
cat /proc/asound/card0/pcm0p/sub0/status                           # state RUNNING, owner=tinyplay.real
cat /tmp/nanoaudio.done                                            # 期望 startup / ready / net-ready
grep -c 'pcm fifo opened' /tmp/nanoaudio.log                       # 期望 1（只开一次）

# 3 死循环是否修好（隔 60 秒两次取样比较大小）
ls -l /mnt/UDISK/nanodo-logs/eth0_boot.log

# 4 闸门是否干净
cat /tmp/nanodo-hotspot-launch.log    # 期望为空
cat /tmp/nanodo-hotspot.log           # 期望为空

# 5 主程序与内存
pidof nd-v26bx
grep -E 'MemAvailable|Committed_AS' /proc/meminfo
dmesg | grep -i 'out of memory'      # 期望无输出

# 6 联网
tail -20 /mnt/UDISK/nanodo-logs/nanodo.log    # MQTT 已连接 / 信令 connected
```

全部符合即为通过。2026-11-24 两次冷启动均通过，用户现场确认显示、语音、联网三项正确。

---

## 6. 相关文件

| 文件 | 大小 | 说明 |
|---|---|---|
| `/etc/init.d/S02nanoaudio` | 1,586 B | 音频常驻（见 `AUDIO_CHAIN.md`） |
| `/etc/init.d/S03audio` | 942 B | 设 mixer + 播 startup；stop 播 shutdown |
| `/etc/init.d/S41eth0` | 3,528 B | 有线优先与路由（**2026-11-24 已修**） |
| `/etc/init.d/S45nanodo` | — | 唯一联网判定 + 起 `nd-v26bx`（等 IP 最多 25 秒） |
| `/etc/init.d/S90tdrtc` | — | 调 `onboard-launch.sh` |
| `/home/nanodo-hotspot/onboard-launch.sh` | 2,746 B | 启动闸门（**2026-11-24 已修**） |
| `/usr/bin/nanodo-box.sh` | 1,300 B | 兜底拉起主程序 |

备份：`/mnt/UDISK/nanodo-backup-20261124/` 下有 `S41eth0.bak-20261124`、
`onboard-launch.sh.bak-20261124`。

> 铁律：`/etc/init.d` 目录里的备份绝不能用 `S*` 开头（rcS 会按顺序执行它）。
