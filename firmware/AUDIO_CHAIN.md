# NanoDo 音频播放链路（权威说明）

> 最后校验：2026-11-24，1 号板（10.0.0.106）冷启动 + 实播验证通过。
> **这条链路是永久设计，不是临时补丁。拆任何一环，「咔」声立刻全部回来。**

---

## 1. 这条链路解决什么问题

板子的 codec 有个物理特性：**每打开一次 PCM，喇叭就会「咔」一声**（功放上下电冲击）。

早期实现是「播一条 wav = 起一个 `tinyplay` 进程 = 打开一次 PCM = 播完关闭」，于是开机时的
startup、ready、联网提示、检测提示、报警、关机，每一条前面都带一声「咔」。用户体感极差。

解法只有一个方向：**让 PCM 在整个开机周期里只打开一次、永不关闭**，空闲时持续喂静音，
让功放保持通电稳定状态。为此需要「常驻播放器 + 喂料器 + 兼容层」三件套。

---

## 2. 三件套（缺一不可）

| 组件 | 路径 | 职责 |
|---|---|---|
| 常驻播放器 | `/usr/bin/tinyplay.real`（17,816 B，Jul 8 2022，原厂） | 开机起一次，`tinyplay.real /tmp/nanoaudio.pcm` 阻塞读 FIFO 写 ALSA，永不退出 |
| 喂料器 | `/usr/bin/nanoaudio`（1,441,944 B，Nov 10 19:32） | 读 `/tmp/nanoaudio.ctl` 的命令，解析 wav 头、解码、写入 PCM FIFO；空闲喂静音 |
| 兼容层 | `/usr/bin/tinyplay`（1,240 B 的 shell） | 所有调用方仍写 `tinyplay <wav>`，它把请求转成一条 `play <wav>` 命令，**并保持阻塞语义** |
| 启动脚本 | `/etc/init.d/S02nanoaudio`（1,586 B） | 建 FIFO、设 mixer、依次拉起常驻播放器与喂料器 |

**关键点：`/usr/bin/tinyplay` 不是原厂二进制，是兼容层 shell。原厂被改名成 `tinyplay.real`。**
所以任何「把 tinyplay 改成 `exec tinyplay.real "$@"`」的念头，都等于拆掉这条链路。

---

## 3. 数据流

```
调用方（S03audio / 主程序 playAudio / 配网 wifi-hotspot / shutdown.py）
        │  tinyplay /home/res/audio/xxx.wav
        ▼
/usr/bin/tinyplay  （兼容层 shell）
        │  printf 'play <wav>' > /tmp/nanoaudio.ctl
        │  然后每 0.2s 查 /tmp/nanoaudio.done 行数，等到增加才返回（最多 60s）
        ▼
nanoaudio  （喂料器）
        │  按 wav 头解码 → 重采样/转声道 → 写 PCM 原始数据
        ▼
/tmp/nanoaudio.pcm  （FIFO）
        ▼
tinyplay.real  （常驻，开机起一次）
        ▼
/dev/snd/pcmC0D0p  （S16_LE / 2ch / 48000，state=RUNNING 常驻）
        ▼
audiocodec → LINEOUT → SPK
```

三个 FIFO / 标记文件：

- `/tmp/nanoaudio.pcm` — PCM 数据管道（FIFO）
- `/tmp/nanoaudio.ctl` — 命令管道（FIFO），内容格式 `play <路径>`
- `/tmp/nanoaudio.done` — 完成标记（普通文件），每播完一条追加一行文件名

`nanoaudio.log` 写 `/tmp/nanoaudio.log`，每条播放留三行：
`queued: <wav> (时长s)` → `play start: <wav>` → `play done: <wav>`。

---

## 4. 兼容层的降级路径（很重要，别删）

兼容层在下面三种情况下会**自动退回**真正的 `tinyplay.real`，保证功能不丢：

```sh
if [ ! -f "$WAV" ] || [ ! -p "$CTL" ]; then exec "$REAL" "$@"; fi
if ! ps | grep -v grep | grep -q nanoaudio; then exec "$REAL" "$@"; fi
printf 'play %s\n' "$WAV" > "$CTL" 2>/dev/null || exec "$REAL" "$@"
```

也就是说：喂料器没起来、FIFO 不存在、或者不是普通文件路径时，仍然能出声，只是会「咔」。
这条降级路径是**兜底安全网**，不是「还可以走直通」的许可。

降级的代价 = 咔声回来。
兜底的意义 = 宁可咔一声，也不能没声音。

---

## 5. 开机顺序（决定这一步能不能成立）

```
S02nanoaudio start   ← 必须在任何播放之前完成
   1. tinymix 设 LINEOUT Switch / SPK Switch / LINEOUT volume 31
   2. mkfifo /tmp/nanoaudio.pcm 和 /tmp/nanoaudio.ctl
   3. setsid tinyplay.real /tmp/nanoaudio.pcm &   （先起，它会阻塞等写端）
   4. sleep 1
   5. setsid nanoaudio &                          （再起喂料器）
   6. sleep 1
S03audio             ← 播 startup.wav，此时走兼容层，无咔
S45nanodo            ← 起主程序，主程序播 ready.wav（开机动画段）
主程序联网后          ← 播 net-ready.wav
```

判断是否真的生效，看这一条就够：

```sh
cat /proc/asound/card0/pcm0p/sub0/status
# 期望: state: RUNNING   owner_pid: <tinyplay.real 的 pid>
```

`owner_pid` 必须一直是 `tinyplay.real` 的 PID。如果 owner 变成别人、或者 PCM 文件消失，
说明链路已被破坏。

---

## 6. 实测数据（2026-11-24）

```
PCM:            S16_LE / 2 channels / 48000 Hz / period 1024 / buffer 2048 / state RUNNING
net-ready.wav:  文件 4.32s，实际阻塞 4.62s（差值 = 命令与等待开销）
nanoaudio      VmRSS 4,304 kB
tinyplay.real  VmRSS   476 kB
合计常驻代价   ≈ 4.8 MB
```

**16k 单声道 wav 在这条链路下可以正确播放**（实测 4.32 秒文件播 4.62 秒，比例正确）。
喂料器按 wav 头解析并内部转成 2ch/48k，所以对外统一 16k 单声道文件是安全的。

### 冷启动实测（2026-11-24 16:39 上电，1 号机）

```
00:00:11  nanoaudio start, pid=908            ← 开机 11 秒起，早于任何一次播放
00:00:12  first play seen, opening pcm        ← PCM 全程只打开这一次
00:00:12  queued: /home/res/audio/startup.wav (3.24s)
00:00:16  play done: /home/res/audio/startup.wav
16:40:00  queued: /home/res/audio/ready.wav (2.79s)
16:40:02  play done: /home/res/audio/ready.wav
16:40:05  queued: /home/res/audio/net-ready.wav (4.32s)
16:40:09  play done: /home/res/audio/net-ready.wav
```

`pcm fifo opened` / `stream started` 在整个开机周期内**只出现一次**。
`/proc/asound/card0/pcm0p/sub0/status` 显示 `state: RUNNING`、`owner_pid 906`（即
`tinyplay.real /tmp/nanoaudio.pcm`），开机 93 秒后仍是同一个 PID。

三段语音（startup → ready → net-ready）连续播放，用户当场确认「听着都对了」，
即**全程无咔声**。这是这条链路成立与否的唯一验收标准。

---

## 7. 铁律（违反即回退事故）

1. **`/usr/bin/tinyplay` 必须保持为兼容层 shell（1,240 B），禁止改成 `exec tinyplay.real "$@"`。**
2. **`/etc/init.d/S02nanoaudio` 必须留在 `/etc/init.d` 里，禁止移出、改名、或改成不启动。**
3. `/etc/init.d` 目录里的备份**绝不能用 `S*` 开头**（rcS 会按顺序执行它）。备份一律放
   `/mnt/UDISK/nanodo-backup-*/`。
4. 排查「某条语音没响」时，**不许动这条链路**。先查「谁该播却没播」，再查文件是否存在、
   采样率是否正确。播放链路本身只在「完全没声音」时才怀疑。
5. 新增任何播放调用，一律写 `tinyplay <wav>`，不要绕开兼容层直接调 `tinyplay.real`。

---

## 8. 事故记录：2026-11-24 拆链路（已复原）

**现象**：排查「上电听不到联网语音」时，误判为播放链路问题，做了两个错误动作：

```sh
# 错误动作 1
/usr/bin/tinyplay  ->  #!/bin/sh \n exec /usr/bin/tinyplay.real "$@"
# 错误动作 2
mv /etc/init.d/S02nanoaudio /mnt/UDISK/nanodo-backup-20261124/S02nanoaudio.bak
```

**后果**：PCM 每次播放重新打开，每一段音频前重新出现「咔」。

**根因澄清**：联网语音没响与播放链路**无关**。真实原因是：

- 主程序联网后没有任何播 `net-ready.wav` 的语句（只在开机动画前播 `ready.wav`）；
- 配网程序 `wifi-hotspot` 有 `--speech` 语音，但有线上电时它一启动就因
  `normal application is already running` 退出，走不到 `ready` 状态。

也就是说：**不是播不出来，是根本没人让它播。**

**复原动作**（2026-11-24 16:36 完成）：

```sh
cp -f /mnt/UDISK/nanodo-backup-20261124/tinyplay.nanoaudio-shim-20261124 /usr/bin/tinyplay
chmod 755 /usr/bin/tinyplay
cp -f /mnt/UDISK/nanodo-backup-20261124/S02nanoaudio.bak /etc/init.d/S02nanoaudio
chmod 755 /etc/init.d/S02nanoaudio
sh /etc/init.d/S02nanoaudio start
```

复原后实测：PCM 一次打开常驻、`net-ready.wav` 完整播完、无咔声，用户当场确认「现在对了」。

**教训**：音频「咔」声和音频「没响」是两类完全不同的问题。前者是链路问题，后者是调用方问题。
2026-11-24 的处置把第二类当第一类治，代价是拆掉了一个已经调好的链路。

---

## 9. 快速自检

```sh
# 链路是否在
ls -l /tmp/nanoaudio.pcm /tmp/nanoaudio.ctl /tmp/nanoaudio.done
ps | grep -E 'nanoaudio|tinyplay'
cat /proc/asound/card0/pcm0p/sub0/status     # state: RUNNING, owner_pid = tinyplay.real

# tinyplay 必须是 shell 兼容层（1,240 字节左右，首行 #!/bin/sh）
sed -n '1,3p' /usr/bin/tinyplay

# 手动播一条并核对时长
/usr/bin/tinyplay /home/res/audio/net-ready.wav
tail -3 /tmp/nanoaudio.log                  # queued / play start / play done
tail -1 /tmp/nanoaudio.done
```

---

## 10. 相关文件校验

| 文件 | 大小 | 说明 |
|---|---|---|
| `/usr/bin/tinyplay` | 1,240 B | 兼容层 shell（**必须保留**） |
| `/usr/bin/tinyplay.real` | 17,816 B | 原厂播放器（Jul 8 2022），被兼容层调用 |
| `/usr/bin/nanoaudio` | 1,441,944 B | 喂料器（Nov 10 19:32） |
| `/etc/init.d/S02nanoaudio` | 1,586 B | 启动脚本（Nov 10 19:32） |
| `/etc/init.d/S03audio` | 942 B | 设 mixer + 播 `startup.wav`；stop 时播 `shutdown.wav` |
| `/home/res/audio/net-ready.wav` | 138,406 B | 联网提示，4.32s，16k/1ch/16bit |

备份位置：`/mnt/UDISK/nanodo-backup-20261124/tinyplay.nanoaudio-shim-20261124`、
`/mnt/UDISK/nanodo-backup-20261124/S02nanoaudio.bak`。
