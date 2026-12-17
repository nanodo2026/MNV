package signal

// 蓝色 LED（GPIO 224）的唯一控制点。
//
// 这块板子的蓝灯只有一个物理引脚，却要表达三档链路状态：
//
//	LEDOff   不亮   —— 外网不通（网线没插 / WiFi 没关联 / 拨号失败）
//	LEDSolid 常亮   —— 外网通，但信令（WebSocket）还没连上
//	LEDBlink 闪烁   —— 信令已连，全链路可用（200 ms 翻转一次）
//
// 三态严格单调递进，所以看到「亮但不闪」就等于「网络没问题，问题在信令」。
//
// 为什么全部集中到这个 goroutine：
// 旧实现在 Connection 里各写一份 gpio，blink 是 for{} 死循环，
// ticker.Stop() 之后 goroutine 永远卡在 channel 接收上，每断线重连一次泄漏一个；
// 多个写者抢同一个 value 文件还会互相打翻电平。现在写者只有一个。
//
// 为什么不轮询：只有在 LEDBlink 期间才按 200 ms 翻转，常亮和熄灭是「设一次然后
// 阻塞在 channel 上」，不产生任何定时唤醒和 sysfs 写入。整块开销约一个 channel
// 加一个 ticker，几十 KiB 级别，对 55 MB 的板子可以忽略。

import (
	"sync"
	"time"

	"periph.io/x/conn/v3/gpio"
	"periph.io/x/conn/v3/gpio/gpioreg"
	"periph.io/x/host/v3"
)

// ledGPIO 是蓝灯的 GPIO 编号。板端对应 /sys/class/gpio/gpio224。
const ledGPIO = "224"

const (
	LEDOff   = 0
	LEDSolid = 1
	LEDBlink = 2
)

var (
	ledOnce sync.Once
	// 容量 1：只保留最新一个目标状态，中间态没有意义，也不会堆积。
	ledCh = make(chan int, 1)
)

// SetLED 设定蓝灯目标状态，可并发、非阻塞调用。首次调用会启动控制 goroutine。
func SetLED(state int) {
	ledOnce.Do(func() { go ledLoop() })
	select {
	case ledCh <- state:
	default:
		// 缓冲已满：丢掉旧值再写最新值，保证最终收敛到最后一次设定。
		select {
		case <-ledCh:
		default:
		}
		select {
		case ledCh <- state:
		default:
		}
	}
}

func ledLoop() {
	if _, err := host.Init(); err != nil {
		return
	}
	p := gpioreg.ByName(ledGPIO)
	if p == nil {
		// 引脚被别的驱动占用或未导出：直接放弃，绝不让程序崩掉。
		return
	}

	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()

	p.Out(gpio.Low)
	lightOn := false

	for {
		state := <-ledCh
		lightOn = false

		if state == LEDSolid {
			p.Out(gpio.High)
			lightOn = true
		}

		// 只有闪烁态需要持续翻转；一旦收到别的状态就退出内层，回到阻塞等待。
		for state == LEDBlink {
			select {
			case s := <-ledCh:
				state = s
				switch state {
				case LEDSolid:
					p.Out(gpio.High)
					lightOn = true
				case LEDOff:
					p.Out(gpio.Low)
					lightOn = false
				}
			case <-tick.C:
				lightOn = !lightOn
				if lightOn {
					p.Out(gpio.High)
				} else {
					p.Out(gpio.Low)
				}
			}
		}
	}
}
