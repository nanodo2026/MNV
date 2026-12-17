#!/bin/sh
# nanodo USB HID KVM gadget 启动脚本
#   平台: V851SE / sun8iw21p1 (Tina Linux 4.9.191)
#   作用: 把唯一的 USB 口切成 device，挂 FunctionFS HID 键鼠（VID 1209 / PID 4b4d）
#
# 顺序不可颠倒：先让 gadget 绑上 UDC（此时 otg_role 还是 null），
#               再 echo usb_device 触发 sunxi_usb_device_enable() 真正初始化控制器并拉 D+。
#               sunxi_usb_device_enable() 只有在 udc->driver 已绑定 && is_udc_enable 时才拉上拉。

G=/sys/kernel/config/usb_gadget/g1
LOG=/tmp/ndkvm.log
say() { echo "$(date +%H:%M:%S) $*" >>$LOG; }

say "ndkvm_hid: start (arg=$1)"

mkdir -p /sys/kernel/config
grep -q configfs /proc/mounts || mount -t configfs none /sys/kernel/config

# reset 模式：解绑 + 角色回 null，模拟一次干净的热插拔后再重新绑定
if [ "$1" = "reset" ]; then
    echo "" > $G/UDC 2>/dev/null
    say "reset: unbind"
    sleep 1
    echo null > /sys/devices/platform/soc/usbc0/otg_role 2>/dev/null
    sleep 2
fi

if [ ! -d $G ]; then
    mkdir $G || say "mkdir g1 failed"
    echo 0x1209 > $G/idVendor
    echo 0x4b4d > $G/idProduct
    echo 0x0200 > $G/bcdUSB
    echo 0x0201 > $G/bcdDevice
    mkdir $G/strings/0x409
    echo NDKVM0000001 > $G/strings/0x409/serialnumber
    echo Nanodo > $G/strings/0x409/manufacturer
    echo "Nanodo KVM HID" > $G/strings/0x409/product
    mkdir $G/configs/c.1
    mkdir $G/configs/c.1/strings/0x409
    echo kvm > $G/configs/c.1/strings/0x409/configuration
    echo 250 > $G/configs/c.1/MaxPower
    say "g1 created"
fi

[ -d $G/functions/ffs.hid ] || mkdir $G/functions/ffs.hid
[ -L $G/configs/c.1/ffs.hid ] || ln -s $G/functions/ffs.hid $G/configs/c.1/ffs.hid

mkdir -p /dev/ffs-hid
grep -q functionfs /proc/mounts || mount -t functionfs hid /dev/ffs-hid

if [ -z "$(ps | grep ffs_hid.py | grep -v grep)" ]; then
    rm -f /tmp/ffs.log
    setsid python3 /usr/bin/ffs_hid.py >/tmp/ffs.out 2>&1 </dev/null &
    say "daemon spawned"
fi

# 等待守护写完描述符（开机时 python3 启动慢，最多等 25 秒），再绑 UDC
# 注意：本板 busybox 的 sleep 不支持小数（sleep 0.5 会报 invalid number 而被忽略），只能用整秒
i=0
while [ $i -lt 25 ]; do
    if grep -q "strings written" /tmp/ffs.log 2>/dev/null; then
        break
    fi
    sleep 1
    i=$((i + 1))
done
say "descriptor wait loops=$i"

# 如果角色已经是 device 但 UDC 没绑上，说明顺序错了，先回 null
cur=$(cat $G/UDC 2>/dev/null)
if [ -z "$cur" ]; then
    role=$(cat /sys/devices/platform/soc/usbc0/otg_role 2>/dev/null)
    if [ "$role" = "usb_device" ]; then
        say "order fix: role back to null before bind"
        echo null > /sys/devices/platform/soc/usbc0/otg_role 2>/dev/null
        sleep 3
    fi
fi

# 绑 UDC，失败重试（描述符没就绪时会 -ENODEV / rc=1）
n=0
while [ $n -lt 6 ]; do
    cur=$(cat $G/UDC 2>/dev/null)
    if [ -n "$cur" ]; then
        say "udc bound: $cur"
        break
    fi
    echo 4100000.udc-controller > $G/UDC 2>/dev/null
    rc=$?
    sleep 1
    cur=$(cat $G/UDC 2>/dev/null)
    say "udc bind try=$n rc=$rc bound=$cur"
    [ -n "$cur" ] && break
    n=$((n + 1))
done

cur=$(cat $G/UDC 2>/dev/null)
if [ -z "$cur" ]; then
    say "FATAL: udc bind failed, role NOT switched"
    exit 1
fi

# 绑成功后才切角色（顺序不可颠倒）
role=$(cat /sys/devices/platform/soc/usbc0/otg_role 2>/dev/null)
if [ "$role" = "usb_device" ]; then
    say "role already usb_device"
else
    echo usb_device > /sys/devices/platform/soc/usbc0/otg_role
    say "role usb_device rc=$?"
fi

say "ndkvm_hid: done"
