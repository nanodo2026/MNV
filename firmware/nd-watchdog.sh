#!/bin/sh
# nd-watchdog: restart nanodo main firmware if it dies (e.g. OOM-killed).
# APP path is read from /etc/init.d/S45nanodo so firmware upgrades follow.
# Installers: touch /tmp/nd-watchdog-inhibit before swapping firmware,
# remove it after, or the watchdog will restart the old binary mid-install.
LOG=/mnt/UDISK/nanodo-logs/watchdog.log
mkdir -p /mnt/UDISK/nanodo-logs 2>/dev/null
log() { echo "$(date '+%Y-%m-%d %H:%M:%S' 2>/dev/null) $*" >> "$LOG"; }

PIDF=/tmp/nd-watchdog.pid
if [ -f "$PIDF" ]; then
    old=$(cat "$PIDF" 2>/dev/null)
    if [ -n "$old" ] && [ "$old" != "$$" ] && kill -0 "$old" 2>/dev/null; then
        exit 0
    fi
fi
echo $$ > "$PIDF"
echo -1000 > "/proc/$$/oom_score_adj" 2>/dev/null

app_pid() {
    for d in /proc/[0-9]*; do
        c=$(cat "$d/comm" 2>/dev/null)
        case "$c" in
            nd-v26bx-muse*) echo "${d#/proc/}"; return 0 ;;
        esac
    done
    return 1
}

start_app() {
    APP=$(sed -n 's/^APP=//p' /etc/init.d/S45nanodo 2>/dev/null | sed -n '1p')
    [ -n "$APP" ] && [ -x "$APP" ] || APP=/usr/bin/nd-v26bx-muse-32
    log "main firmware missing, starting $APP"
    # Defragment: with COMPACTION disabled, fragmented pagecache leaves no
    # order-2 block and the app OOM-dies exec'ing a child (2026-12-30).
    sync
    echo 3 > /proc/sys/vm/drop_caches 2>/dev/null
    # Kill leftover KVM HID helper: app respawns it, it survives app death
    # and eats RAM/fragmentation (KVM autostart is off by frank's decision).
    for d in /proc/[0-9]*; do
        if grep -q ffs_hid "$d/cmdline" 2>/dev/null; then
            kill "${d#/proc/}" 2>/dev/null
        fi
    done
    cd /usr/local/bin || return 1
    GOGC=50 GOMEMLIMIT=20MiB setsid "$APP" >> /tmp/ndapp.log 2>&1 < /dev/null &
    # Protect main firmware from OOM killer: sacrifice helpers first.
    sleep 3
    p=$(app_pid) && echo -500 > "/proc/$p/oom_score_adj" 2>/dev/null
}

uptime_s() { cut -d. -f1 /proc/uptime; }

log "watchdog started pid=$$"
miss=0
restarts=0
window=$(uptime_s)
while true; do
    if [ -f /tmp/nd-watchdog-inhibit ]; then
        miss=0
        sleep 10
        continue
    fi
    if app_pid >/dev/null; then
        miss=0
    else
        miss=$((miss + 1))
        if [ "$miss" -ge 2 ]; then
            now=$(uptime_s)
            if [ $((now - window)) -gt 3600 ]; then
                window=$now
                restarts=0
            fi
            if [ "$restarts" -ge 10 ]; then
                log "too many restarts in 1h, backing off 300s"
                sleep 300
            else
                start_app
                restarts=$((restarts + 1))
                miss=0
                sleep 15
                continue
            fi
            miss=0
        fi
    fi
    sleep 10
done
