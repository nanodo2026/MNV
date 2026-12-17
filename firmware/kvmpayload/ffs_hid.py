#!/usr/bin/env python3
"""nanodo / V851SE (sun8iw21p1) 用户态 HID 键鼠守护（FunctionFS，无需改内核）

关键约束（都踩过坑）：
  - 该 UDC 只有 1 个中断端点（ep5 = 0x85），内核 f_hid 强制要 IN+OUT 两个中断端点，
    所以只能用 FunctionFS 由用户态提供 HID 描述符。
  - 事件号本内核从 0 开始：BIND=0 UNBIND=1 ENABLE=2 DISABLE=3 SETUP=4 SUSPEND=5 RESUME=6
  - 必须再写一个 strings 描述符（可全空）struct.pack('<IIII', 2,16,0,0)，否则 bind 返回 -ENODEV
  - 类请求带 OUT 数据（SET_REPORT，键盘 LED）时，必须把数据从 ep0 读走再让驱动做状态阶段；
    否则控制传输失败，Windows 会把该 interface 停掉（表现为键盘完全无反应）
  - 接口用标准 HID（bInterfaceSubClass=0 / bInterfaceProtocol=0）+ Report ID；
    声明成 boot(1/1) 会让主机按 8 字节无 ID 解析，Report ID 被当成修饰键

控制入口（两条都支持，读后即删/流式）：
  /tmp/kvm_fifo            常驻 FIFO，WebRTC/后端持续写入用（推荐）
  /tmp/kvm_cmd             一次性命令文件（调试用）

命令格式：
  key 0x04              按一下 'a'（0x04=HID keycode）
  keydown 0xE0          按住左 Ctrl
  keyup                 全部释放
  mod 0x02              只设修饰键（Shift=0x02 Ctrl=0x01 Alt=0x04 GUI=0x08 右侧 0x10/0x20/0x40/0x80）
  report 0x02 0x04      完整键盘报文：修饰键 + 最多 6 个同时按下的键（dsjka 组合键/大写必用）
  mouse 10 -5           相对移动 dx dy
  mouse 10 -5 -1        带滚轮
  mousestate 0x01 10 5  按住鼠标左键移动（拖拽）；0x01 左 0x02 右 0x04 中
  click 0x01            单击
  raw 0200080000        直接发原始 report（2 字节 ID 在前）
"""
import errno
import os
import select
import struct
import time

BASE = '/dev/ffs-hid'
EP0 = BASE + '/ep0'
LOG = '/tmp/ffs.log'
FIFO = '/tmp/kvm_fifo'
CMDF = '/tmp/kvm_cmd'

REPORT_DESC = bytes.fromhex(
    '05010906a1018501050719e029e715002501750195088102950175088101'
    '95057501050819012905910295017503910195067508150025650507190029658100c0'
    '05010902a10185020901a10005091901290315002501950375018102950175058101'
    '05010930093109381581257f750895038106c0c0')

IFACE = struct.pack('<BBBBBBBBB', 9, 4, 0, 0, 1, 3, 0, 0, 0)
HIDD = struct.pack('<BBHBBBH', 9, 0x21, 0x0111, 0, 1, 0x22, len(REPORT_DESC))
FS_EP = struct.pack('<BBBBHB', 7, 5, 0x85, 0x03, 9, 10)
HS_EP = struct.pack('<BBBBHB', 7, 5, 0x85, 0x03, 9, 4)

FS_DESCS = IFACE + HIDD + FS_EP
HS_DESCS = IFACE + HIDD + HS_EP
TOTAL = 20 + len(FS_DESCS) + len(HS_DESCS)
BLOB = struct.pack('<IIIII', 3, TOTAL, 3, 3, 3) + FS_DESCS + HS_DESCS
STRINGS = struct.pack('<IIII', 2, 16, 0, 0)


def log(msg):
    try:
        with open(LOG, 'a') as f:
            f.write(time.strftime('%H:%M:%S ') + str(msg) + '\n')
    except Exception:
        pass


def main():
    ep0 = os.open(EP0, os.O_RDWR)
    n = os.write(ep0, BLOB)
    log('descriptors written %d/%d' % (n, len(BLOB)))
    n = os.write(ep0, STRINGS)
    log('strings written %d/%d' % (n, len(STRINGS)))

    if not os.path.exists(FIFO):
        try:
            os.mkfifo(FIFO, 0o666)
            log('fifo created %s' % FIFO)
        except Exception as exc:
            log('mkfifo fail: %s' % exc)
    fifo_fd = None
    try:
        # O_RDWR 打开，保证没有写端时也不会 EOF/阻塞
        fifo_fd = os.open(FIFO, os.O_RDWR | os.O_NONBLOCK)
        log('fifo opened')
    except Exception as exc:
        log('fifo open fail: %s' % exc)
    fifo_buf = ''

    ep_in = [None]

    def send(data):
        if ep_in[0] is None:
            log('send skipped: endpoint not enabled')
            return False
        try:
            os.write(ep_in[0], data)
            return True
        except OSError as exc:
            log('ep write fail: %s' % exc)
            return False

    def drain_ep0(wlen):
        left = wlen
        while left > 0:
            chunk = os.read(ep0, left)
            if not chunk:
                break
            left -= len(chunk)
        if left:
            log('ep0 out short read, left=%d' % left)

    def reply(data, wlen, dir_in):
        try:
            if dir_in:
                os.write(ep0, b'' if data is None else data[:wlen])
            elif wlen:
                drain_ep0(wlen)     # 把主机发来的数据读走，状态阶段由驱动完成
            else:
                os.write(ep0, b'')
        except OSError as exc:
            if exc.errno == errno.ESHUTDOWN:
                log('ep0 shutdown')
            else:
                log('ep0 reply fail(%s): %s' % (exc.errno, exc))

    def run_cmd(line):
        parts = line.split()
        if not parts:
            return
        try:
            if parts[0] == 'key' and len(parts) >= 2:
                code = int(parts[1], 0)
                send(bytes([1, 0, 0, code, 0, 0, 0, 0, 0]))
                time.sleep(0.05)
                send(bytes([1, 0, 0, 0, 0, 0, 0, 0, 0]))
                log('key %s sent' % parts[1])
            elif parts[0] == 'keydown' and len(parts) >= 2:
                send(bytes([1, 0, 0, int(parts[1], 0), 0, 0, 0, 0, 0]))
                log('keydown %s sent' % parts[1])
            elif parts[0] == 'keyup':
                send(bytes([1, 0, 0, 0, 0, 0, 0, 0, 0]))
                log('keyup sent')
            elif parts[0] == 'mod' and len(parts) >= 2:
                send(bytes([1, int(parts[1], 0) & 0xff, 0, 0, 0, 0, 0, 0, 0]))
                log('mod %s sent' % parts[1])
            elif parts[0] == 'report':
                # report <mod> [k1..k6] —— 完整键盘报文，修饰键与按键同时生效
                mod = int(parts[1], 0) & 0xff if len(parts) >= 2 else 0
                keys = [int(p, 0) & 0xff for p in parts[2:8]]
                while len(keys) < 6:
                    keys.append(0)
                send(bytes([1, mod, 0] + keys))
                log('report mod=%d keys=%s sent' % (mod, keys))
            elif parts[0] == 'mousestate' and len(parts) >= 3:
                # mousestate <buttons> <dx> <dy> [wheel] —— 按住键位移动（拖拽用）
                btn = int(parts[1], 0) & 0xff
                dx = int(parts[2], 0)
                dy = int(parts[3], 0)
                wheel = int(parts[4], 0) if len(parts) > 4 else 0
                send(bytes([2, btn, dx & 0xff, dy & 0xff, wheel & 0xff]))
                log('mousestate btn=%d %d %d %d sent' % (btn, dx, dy, wheel))
            elif parts[0] == 'mouse' and len(parts) >= 3:
                dx = int(parts[1], 0)
                dy = int(parts[2], 0)
                wheel = int(parts[3], 0) if len(parts) > 3 else 0
                send(bytes([2, 0, dx & 0xff, dy & 0xff, wheel & 0xff]))
                log('mouse %d %d %d sent' % (dx, dy, wheel))
            elif parts[0] == 'click' and len(parts) >= 2:
                btn = int(parts[1], 0) & 0xff
                send(bytes([2, btn, 0, 0, 0]))
                time.sleep(0.05)
                send(bytes([2, 0, 0, 0, 0]))
                log('click %d sent' % btn)
            elif parts[0] == 'raw':
                send(bytes.fromhex(line.split(None, 1)[1]))
                log('raw sent')
        except Exception as exc:
            log('cmd err %s: %s' % (line, exc))

    while True:
        readfds = [ep0]
        if fifo_fd is not None:
            readfds.append(fifo_fd)
        try:
            r, _, _ = select.select(readfds, [], [], 0.2)
        except Exception as exc:
            log('select err: %s' % exc)
            time.sleep(0.2)
            continue

        if fifo_fd is not None and fifo_fd in r:
            try:
                chunk = os.read(fifo_fd, 4096).decode('utf-8', 'ignore')
                fifo_buf += chunk
                while '\n' in fifo_buf:
                    line, fifo_buf = fifo_buf.split('\n', 1)
                    run_cmd(line.strip())
            except Exception as exc:
                log('fifo read err: %s' % exc)

        if ep0 in r:
            try:
                buf = os.read(ep0, 12)
                if len(buf) >= 12:
                    reqtype, req, value, index, length = struct.unpack('<BBHHH', buf[0:8])
                    etype = buf[8]
                    log('event %d reqtype=0x%02x req=0x%02x val=0x%04x idx=%d len=%d'
                        % (etype, reqtype, req, value, index, length))
                    if etype == 2:                      # ENABLE
                        try:
                            ep_in[0] = os.open(BASE + '/ep1', os.O_WRONLY | os.O_NONBLOCK)
                            log('ENABLE, ep1 opened')
                        except Exception as exc:
                            log('open ep1 fail: %s' % exc)
                    elif etype == 3:                    # DISABLE
                        if ep_in[0] is not None:
                            try:
                                os.close(ep_in[0])
                            except Exception:
                                pass
                        ep_in[0] = None
                        log('DISABLE')
                    elif etype == 4:                    # SETUP
                        dir_in = (reqtype & 0x80) != 0
                        if (reqtype & 0x60) == 0x00 and req == 0x06:
                            dtype = value >> 8
                            if dtype == 0x22:
                                reply(REPORT_DESC, length, True)
                            elif dtype == 0x21:
                                reply(HIDD, length, True)
                            else:
                                reply(None, length, dir_in)
                        elif (reqtype & 0x60) == 0x20:
                            if req == 0x01:             # GET_REPORT
                                rid = value & 0xff
                                if rid == 2:
                                    reply(bytes([2, 0, 0, 0, 0]), length, True)
                                else:
                                    reply(bytes([1, 0, 0, 0, 0, 0, 0, 0, 0]), length, True)
                            elif req in (0x02, 0x03, 0x0A):   # GET_IDLE/GET_PROTOCOL/GET_IDLE
                                reply(bytes([0]), length, True)
                            else:                        # SET_REPORT / SET_IDLE ...
                                reply(None, length, dir_in)
                        else:
                            reply(None, length, dir_in)
            except Exception as exc:
                log('ep0 err: %s' % exc)

        if os.path.exists(CMDF):
            try:
                lines = open(CMDF).read().strip().split('\n')
                os.remove(CMDF)
            except Exception:
                lines = []
            for line in lines:
                run_cmd(line.strip())


if __name__ == '__main__':
    try:
        main()
    except Exception as exc:
        log('FATAL %s' % exc)
        raise
