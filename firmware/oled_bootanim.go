package main

// 开机动画：128x32 OLED，上电后第一时间播放 5 秒 nanodo 形象动画。
// 六套风格（都带硅谷元素），用板端文件 /usr/local/bin/nanodo_boot_style 选择：
//   1 = 斯坦福：棕榈大道透视 + 胡佛塔
//   2 = 芯片晶圆（die 走线点亮）
//   3 = 火箭发射 + 曲速跃迁
//   4 = 环形园区（Apple Park 式圆环自转 + 光点绕行，最后收成 nanodo 的 o）
//   5 = 101 大道：高速透视 + 车流虚线与路灯流光
//   6 = AI 字符：A / I 由神经网络节点连线生长，脉冲沿笔画流动，收成 AI 徽标
// 内容写 1/2/3/4/5/6，重启固件即生效；不写默认 2。

import (
	"log"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"periph.io/x/conn/v3/i2c/i2creg"
	"periph.io/x/host/v3"
)

const (
	bootAnimStyleFile   = "/usr/local/bin/nanodo_boot_style"
	bootAnimDefault     = 6
	bootAnimTotalSecond = 5.0
	bootAnimFrameGap    = 80 * time.Millisecond
)

// oledFB 是 128x32 的单色帧缓冲：4 个 page，每个 page 128 列。
type oledFB struct {
	p [4][128]byte
}

func (f *oledFB) clear() {
	for i := range f.p {
		for j := range f.p[i] {
			f.p[i][j] = 0
		}
	}
}

func (f *oledFB) px(x, y int) {
	if x < 0 || x > 127 || y < 0 || y > 31 {
		return
	}
	f.p[y>>3][x] |= 1 << uint(y&7)
}

// clr 熄灭一个像素（画眼睛瞳孔时用）。
func (f *oledFB) clr(x, y int) {
	if x < 0 || x > 127 || y < 0 || y > 31 {
		return
	}
	f.p[y>>3][x] &^= 1 << uint(y&7)
}

func (f *oledFB) hline(x0, x1, y int) {
	if x0 > x1 {
		x0, x1 = x1, x0
	}
	for x := x0; x <= x1; x++ {
		f.px(x, y)
	}
}

func (f *oledFB) vline(x, y0, y1 int) {
	if y0 > y1 {
		y0, y1 = y1, y0
	}
	for y := y0; y <= y1; y++ {
		f.px(x, y)
	}
}

func (f *oledFB) rect(x0, y0, x1, y1 int) {
	f.hline(x0, x1, y0)
	f.hline(x0, x1, y1)
	f.vline(x0, y0, y1)
	f.vline(x1, y0, y1)
}

func (f *oledFB) fill(x0, y0, x1, y1 int) {
	for y := y0; y <= y1; y++ {
		f.hline(x0, x1, y)
	}
}

func (f *oledFB) text(y, x int, s string) {
	for i := 0; i < len(s); i++ {
		g, ok := font8x8[s[i]]
		if !ok {
			g = font8x8['?']
		}
		for col := 0; col < 8; col++ {
			b := g[col]
			for bit := 0; bit < 8; bit++ {
				if b&(1<<uint(bit)) != 0 {
					f.px(x+i*8+col, y+bit)
				}
			}
		}
	}
}

// text16 用 16×8 字模写字：y 是字形顶端所在行（0~16），x 是左边起始列。
// 128×32 屏上最多一行 16 个字符（16×8=128），正好占满整屏宽度。
func (f *oledFB) text16(y, x int, s string) {
	for i := 0; i < len(s); i++ {
		g, ok := font16x8[s[i]]
		if !ok {
			g = font16x8['?']
		}
		for col := 0; col < 8; col++ {
			top := g[col]
			bot := g[8+col]
			for bit := 0; bit < 8; bit++ {
				if top&(1<<uint(bit)) != 0 {
					f.px(x+i*8+col, y+bit)
				}
				if bot&(1<<uint(bit)) != 0 {
					f.px(x+i*8+col, y+8+bit)
				}
			}
		}
	}
}

func (f *oledFB) flush(o *OLED128x32) {
	if o == nil || o.dev == nil {
		return
	}
	for page := 0; page < 4; page++ {
		o.dev.Write([]byte{0x00, 0xB0 + byte(page)})
		o.dev.Write([]byte{0x00, 0x00})
		o.dev.Write([]byte{0x00, 0x10})
		buf := make([]byte, 129)
		buf[0] = 0x40
		copy(buf[1:], f.p[page][:])
		o.dev.Write(buf)
	}
}

func bootAnimStyle() int {
	b, err := os.ReadFile(bootAnimStyleFile)
	if err == nil {
		if n, e := strconv.Atoi(strings.TrimSpace(string(b))); e == nil && n >= 1 && n <= 6 {
			return n
		}
	}
	return bootAnimDefault
}

func easeOutCubic(p float64) float64 {
	p = clamp01(p)
	e := 1 - p
	return 1 - e*e*e
}

func clamp01(p float64) float64 {
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// playNanodoBootAnimation 播放 5 秒开机动画；o 为已 Init 过的 OLED。
func playNanodoBootAnimation(o *OLED128x32, style int) {
	if o == nil || o.dev == nil {
		return
	}
	fb := &oledFB{}
	start := time.Now()
	log.Printf("OLED: 开机动画开始 style=%d", style)
	for {
		t := time.Since(start).Seconds()
		if t >= bootAnimTotalSecond {
			break
		}
		fb.clear()
		switch style {
		case 2:
			drawBootChip(fb, t)
		case 3:
			drawBootRocket(fb, t)
		case 4:
			drawBootRingCampus(fb, t)
		case 5:
			drawBootHighway(fb, t)
		case 6:
			drawBootAI(fb, t)
		default:
			drawBootStanford(fb, t)
		}
		fb.flush(o)
		time.Sleep(bootAnimFrameGap)
	}
	fb.clear()
	fb.flush(o)
	log.Printf("OLED: 开机动画结束")
}

// openBootOLED 打开 OLED（periph 的 /dev/i2c-N 要等 host.Init() 才注册进 i2creg，
// driverreg.Init 幂等，后面对 host.Init 的再次调用只会拿到同一份状态）。
// 返回的 close 负责关总线。
func openBootOLED() (*OLED128x32, func(), error) {
	if _, err := host.Init(); err != nil {
		log.Printf("OLED: host.Init 失败，可能跳过显示: %v", err)
	}
	bus, err := i2creg.Open("/dev/i2c-2")
	if err != nil {
		return nil, nil, err
	}
	o := NewOLED128x32(bus, 0x3C)
	if err := o.Init(); err != nil {
		bus.Close()
		return nil, nil, err
	}
	return o, func() { bus.Close() }, nil
}

// playBootAnimationOnce 打开 OLED 并播一遍开机动画。
// 两处调用：main() 启动第一时间，以及 `程序 bootanim` 调试入口（随时重播，不影响常驻进程）。
func playBootAnimationOnce() {
	o, closeFn, err := openBootOLED()
	if err != nil {
		log.Printf("OLED: 开机动画跳过: %v", err)
		return
	}
	defer closeFn()
	playNanodoBootAnimation(o, bootAnimStyle())
}

// chipIDPageSeconds 是 chipid 整屏页保持的秒数，之后让位给正常状态页。
const chipIDPageSeconds = 10

// playChipIDPageOnce 在开机动画之后整屏显示 chipid。
// 两行 16px 大字占满 128x32：第一行 "DEVICE ID"，第二行 chipid 本身（不带 "ID=" 前缀）。
// chipid 是十六进制，转大写后 16px 字模全覆盖（A-F 都有，小写 a-f 没有，会显示成 '?'）。
func playChipIDPageOnce() {
	id := strings.TrimSpace(cf.SN)
	if id == "" {
		if b, err := os.ReadFile(CHIPPath); err == nil {
			id = strings.TrimSpace(string(b))
		}
	}
	if id == "" {
		log.Printf("OLED: chipid 为空，跳过 ID 页")
		return
	}

	o, closeFn, err := openBootOLED()
	if err != nil {
		log.Printf("OLED: chipid 页面跳过: %v", err)
		return
	}
	defer closeFn()

	fb := &oledFB{}
	fb.clear()

	if len(id) > 16 {
		// 特别长的 chipid 折两行，仍然是同一套 8px 字模
		line := "ID=" + id
		fb.text(6, 0, line[:16])
		fb.text(18, 0, line[16:])
	} else {
		// 两行 16px 大字：第一行标题居中，第二行 chipid 居中
		fb.text16(0, (128-9*8)/2, "DEVICE ID")
		fb.text16(16, (128-8*len(id))/2, strings.ToUpper(id))
	}

	fb.flush(o)
	oledIDHoldUntil = time.Now().Add(chipIDPageSeconds * time.Second)
	log.Printf("OLED: chipid 页面 ID=%s", id)
}

// 方案 1：斯坦福。棕榈大道透视推进，尽头胡佛塔升起，云层与飞鸟，最后出字标。
func drawBootStanford(f *oledFB, t float64) {
	horizon := 11
	// 道路两侧边线（透视）
	leftX := func(y int) int {
		p := float64(y-horizon) / float64(31-horizon)
		return 60 - int(52*p)
	}
	rightX := func(y int) int {
		p := float64(y-horizon) / float64(31-horizon)
		return 68 + int(52*p)
	}
	for y := horizon; y <= 31; y++ {
		f.px(leftX(y), y)
		f.px(rightX(y), y)
	}
	// 中线虚线，向观察者方向滚动
	for k := 0; k < 7; k++ {
		ph := math.Mod(float64(k)/7+float64(t)*1.4, 1.0)
		y := horizon + int(ph*ph*float64(31-horizon))
		l := 1 + int(3*ph)
		for dy := 0; dy < l; dy++ {
			if y-dy >= horizon && y-dy <= 31 {
				f.px(64, y-dy)
			}
		}
	}

	// 两侧棕榈树，依次长出
	palmT := clamp01((t - 0.25) / 1.3)
	onRight := true
	for i := 0; i < 6; i++ {
		p := clamp01((palmT - float64(i)*0.13) / 0.4)
		if p <= 0 {
			continue
		}
		near := float64(i) / 6
		ybase := 20 + int(near*10)
		h := int((6 + 6*near) * easeOutCubic(p))
		x := leftX(ybase)
		y := rightX(ybase)
		var tx int
		if onRight {
			tx = x
		} else {
			tx = y
		}
		onRight = !onRight
		f.vline(tx, ybase-h, ybase)
		// 树冠
		top := ybase - h
		f.px(tx-2, top+1)
		f.px(tx-1, top)
		f.px(tx+1, top)
		f.px(tx+2, top+1)
		f.hline(tx-1, tx+1, top+2)
	}

	// 胡佛塔：从地平线升起
	if t > 1.05 {
		th := int(9 * easeOutCubic(clamp01((t-1.05)/0.7)))
		if th > 0 {
			f.fill(62, horizon-th, 66, horizon)
			f.hline(61, 67, horizon-th)
			f.px(64, horizon-th-1)
		}
	}

	// 天空云与飞鸟
	if t > 0.5 {
		for i := 0; i < 3; i++ {
			x := (i*17 + int(t*8)) % 120
			f.hline(x, x+5, 2+i%2)
		}
	}
	if t > 1.6 && t < 2.4 {
		p := (t - 1.6) / 0.8
		bx := int(20 + 90*p)
		by := 5
		f.px(bx, by)
		f.px(bx+1, by-1)
		f.px(bx+2, by)
	}

	// 名字先打在天空，再落到正中
	if t > 2.0 && t < 3.2 {
		n := int((t - 2.0) / 0.12)
		if n > 6 {
			n = 6
		}
		f.text(0, 40, "nanodo"[:n])
	}

	// 收尾：清屏出字标
	if t > 3.25 {
		f.clear()
		f.text(8, 40, "nanodo")
	}
	if t > 3.8 {
		tag := "PALO ALTO"
		n := int((t - 3.8) / 0.07)
		if n > len(tag) {
			n = len(tag)
		}
		f.text(20, 40, tag[:n])
	}
}

// 方案 5：101 大道。高速公路透视，车流虚线飞驰，路灯与远处山谷剪影，最后出字标。
func drawBootHighway(f *oledFB, t float64) {
	horizon := 10
	leftX := func(y int) int {
		p := float64(y-horizon) / float64(31-horizon)
		return 58 - int(50*p)
	}
	rightX := func(y int) int {
		p := float64(y-horizon) / float64(31-horizon)
		return 70 + int(50*p)
	}

	// 路面边线
	for y := horizon; y <= 31; y++ {
		f.px(leftX(y), y)
		f.px(rightX(y), y)
	}
	// 车道虚线（两车道）
	for lane := 0; lane < 2; lane++ {
		for k := 0; k < 9; k++ {
			ph := math.Mod(float64(k)/9+float64(t)*2.0, 1.0)
			y := horizon + int(ph*ph*float64(31-horizon))
			l := 1 + int(4*ph)
			lx := leftX(y) + (rightX(y)-leftX(y))*(lane+1)/3
			for dy := 0; dy < l; dy++ {
				if y-dy > horizon {
					f.px(lx, y-dy)
				}
			}
		}
	}

	// 远处山丘
	if t > 0.3 {
		for x := 0; x < 128; x += 2 {
			h := 3 + int(2*math.Sin(float64(x)*0.18))
			f.px(x, horizon-h)
			f.px(x, horizon-h+1)
		}
	}

	// 路灯：左右各若干，流光沿路面推进
	lights := []struct{ x, y int }{
		{10, 24}, {20, 20}, {30, 16}, {40, 13},
		{86, 13}, {96, 16}, {106, 20}, {116, 24},
	}
	for i, lg := range lights {
		on := math.Mod(float64(t)*2.2+float64(i)*0.35, 1.0) < 0.65
		f.vline(lg.x, lg.y-6, lg.y)
		if on {
			f.px(lg.x-1, lg.y-7)
			f.px(lg.x, lg.y-7)
			f.px(lg.x+1, lg.y-7)
			f.px(lg.x, lg.y-8)
		}
	}

	// 迎面驶来的车（两个亮点 + 尾迹）
	if t > 0.8 {
		for c := 0; c < 2; c++ {
			ph := math.Mod(float64(t)*0.55+float64(c)*0.5, 1.0)
			y := 12 + int(ph*ph*float64(31-12))
			lane := 1
			if c == 1 {
				lane = 2
			}
			cx := leftX(y) + (rightX(y)-leftX(y))*lane/3
			f.px(cx-1, y)
			f.px(cx+1, y)
			f.vline(cx-1, y+1, y+3)
		}
	}

	// 101 路牌
	if t > 1.4 {
		p := clamp01((t - 1.4) / 0.5)
		w := int(14 * p)
		if w >= 14 {
			f.rect(40, 2, 54, 9)
			f.text(2, 41, "101")
		}
	}

	// 收尾
	if t > 3.1 {
		f.clear()
		f.text(8, 40, "nanodo")
	}
	if t > 3.7 {
		tag := "SILICON VALLEY"
		n := int((t - 3.7) / 0.055)
		if n > len(tag) {
			n = len(tag)
		}
		f.text(20, 8, tag[:n])
	}
}

// 方案 2：芯片晶圆。中间一颗 die，四周电路走线一条条点亮，芯片里长出 nanodo 的脸。
func drawBootChip(f *oledFB, t float64) {
	cx0, cy0, cx1, cy1 := 52, 4, 75, 27

	type trace struct {
		x, y, dir, maxLen int
		delay             float64
	}
	traces := []trace{
		{52, 8, 0, 52, 0.15}, {52, 14, 0, 40, 0.30},
		{52, 20, 0, 44, 0.45}, {52, 25, 0, 30, 0.60},
		{75, 8, 1, 52, 0.22}, {75, 14, 1, 40, 0.37},
		{75, 20, 1, 44, 0.52}, {75, 25, 1, 30, 0.67},
		{58, 4, 2, 4, 0.25}, {66, 4, 2, 4, 0.40},
		{58, 27, 3, 5, 0.55}, {66, 27, 3, 5, 0.70},
	}
	for _, tr := range traces {
		p := clamp01((t - 0.5 - tr.delay) / 0.75)
		if p <= 0 {
			continue
		}
		l := int(float64(tr.maxLen) * easeOutCubic(p))
		switch tr.dir {
		case 0:
			f.hline(tr.x-l, tr.x, tr.y)
			if l > 6 {
				f.fill(tr.x-l, tr.y-1, tr.x-l+1, tr.y+1)
			}
		case 1:
			f.hline(tr.x, tr.x+l, tr.y)
			if l > 6 {
				f.fill(tr.x+l, tr.y-1, tr.x+l+1, tr.y+1)
			}
		case 2:
			f.vline(tr.x, tr.y-l, tr.y)
		case 3:
			f.vline(tr.x, tr.y, tr.y+l)
		}
	}

	f.rect(cx0, cy0, cx1, cy1)

	if t > 0.4 {
		for i := 0; i < 6; i++ {
			x := cx0 + 3 + i*4
			f.px(x, cy0-1)
			f.px(x, cy1+1)
		}
		for i := 0; i < 3; i++ {
			y := cy0 + 4 + i*7
			f.px(cx0-1, y)
			f.px(cx1+1, y)
		}
	}

	if t > 1.5 {
		blink := (t > 2.15 && t < 2.25) || (t > 2.55 && t < 2.65)
		eyeY := 12
		if blink {
			f.hline(57, 61, eyeY+2)
			f.hline(66, 70, eyeY+2)
		} else {
			f.fill(58, eyeY, 60, eyeY+3)
			f.fill(67, eyeY, 69, eyeY+3)
		}
		f.hline(60, 67, 20)
		f.px(59, 19)
		f.px(68, 19)
	}

	if t > 2.6 && t < 3.4 && int(math.Mod(t*10, 3)) == 0 {
		f.rect(cx0, cy0, cx1, cy1)
	}

	if t > 3.4 {
		f.clear()
		p := clamp01((t - 3.4) / 0.55)
		size := int(16 - 8*p)
		if size < 8 {
			size = 8
		}
		lx := 10 + int(6*p)
		ly := 12
		f.rect(lx, ly, lx+size-1, ly+size-1)
		f.fill(lx+2, ly+3, lx+3, ly+4)
		f.fill(lx+size-3, ly+3, lx+size-2, ly+4)
		f.text(8, 34, "nanodo")
		if t > 4.15 {
			tag := "SILICON VALLEY"
			n := int((t - 4.15) / 0.055)
			if n > len(tag) {
				n = len(tag)
			}
			f.text(20, 34, tag[:n])
		}
	}
}

// 方案 3：火箭发射。点火抖动、升空拉速度线，横向光条汇聚成曲速跃迁，落到字标。
func drawBootRocket(f *oledFB, t float64) {
	shake := 0
	if t > 0.55 && t < 1.0 {
		shake = int(math.Sin(t * 40 * math.Pi))
	}

	rx := 60 + shake
	ry := 24
	if t > 1.0 {
		ry = 24 - int(52*easeOutCubic((t-1.0)/1.6))
	}

	if t < 2.6 {
		if ry > -14 {
			f.px(rx+4, ry)
			f.hline(rx+3, rx+5, ry+1)
			f.hline(rx+2, rx+6, ry+2)
			f.fill(rx+1, ry+3, rx+7, ry+11)
			f.px(rx, ry+8)
			f.px(rx-1, ry+9)
			f.px(rx+8, ry+8)
			f.px(rx+9, ry+9)
			fl := int(math.Mod(t*14, 3))
			f.fill(rx+2, ry+12, rx+6, ry+12+fl)
			if ry < 26 {
				f.px(rx+1+int(math.Mod(t*10, 3)), ry+15)
				f.px(rx+6-int(math.Mod(t*10, 2)), ry+17)
			}
		}

		if t < 1.0 {
			f.hline(40, 88, 28)
			f.hline(44, 84, 29)
		}

		if t > 1.0 {
			for i := 0; i < 10; i++ {
				x := (i*13 + 5) % 128
				l := 6 + (i%3)*5
				y := 31 + int(math.Mod(float64(i)*7+t*30, 20))
				f.vline(x, y-l, y)
			}
		}
	}

	if t > 2.6 && t < 3.5 {
		p := (t - 2.6) / 0.9
		for i := 0; i < 10; i++ {
			y := 2 + i*3
			half := int((1 - p) * 62)
			f.hline(64-half, 64+half, y)
			if half > 6 {
				f.hline(64-half+3, 64-half+5, y)
				f.hline(64+half-5, 64+half-3, y)
			}
		}
	}

	if t > 3.5 {
		f.text(8, 40, "nanodo")
	}
	if t > 4.0 {
		tag := "SILICON VALLEY"
		n := int((t - 4.0) / 0.055)
		if n > len(tag) {
			n = len(tag)
		}
		f.text(20, 8, tag[:n])
	}
}

// 方案 4：环形园区。圆环自转画出来，环上一颗光点绕行，最后收缩成 nanodo 里的 o。
func drawBootRingCampus(f *oledFB, t float64) {
	// 阶段一：圆环扫掠画出（半径 11，中心偏左）
	if t < 2.9 {
		cx, cy := 30, 15
		r := 11.0
		sweep := clamp01(t/1.1) * 360
		for deg := 0.0; deg < sweep; deg += 1.5 {
			rad := (deg - 90) * math.Pi / 180
			x := cx + int(r*math.Cos(rad))
			y := cy + int(r*math.Sin(rad))
			f.px(x, y)
		}
		// 圆环内侧再画一圈细线，像园区道路
		if t > 0.9 {
			rr := 6.0
			for deg := 0.0; deg < 360; deg += 2.0 {
				rad := (deg - 90) * math.Pi / 180
				f.px(cx+int(rr*math.Cos(rad)), cy+int(rr*math.Sin(rad)))
			}
		}
		// 绕行光点
		if t > 1.0 {
			rad := (t*220 - 90) * math.Pi / 180
			gx := cx + int(r*math.Cos(rad))
			gy := cy + int(r*math.Sin(rad))
			f.fill(gx-1, gy-1, gx+1, gy+1)
		}
		// 中心亮点呼吸
		if t > 1.6 {
			br := 1 + int(1.2+1.2*math.Sin(t*6))
			f.fill(cx-br, cy-br, cx+br, cy+br)
		}
		// 右侧标签逐字打出
		if t > 1.2 {
			tag := "NANODO"
			n := int((t - 1.2) / 0.14)
			if n > len(tag) {
				n = len(tag)
			}
			f.text(4, 50, tag[:n])
		}
		if t > 1.9 {
			first := "SILICON"
			n := int((t - 1.9) / 0.08)
			if n > len(first) {
				n = len(first)
			}
			f.text(16, 50, first[:n])
		}
		return
	}

	// 阶段二：圆环收缩并滑到词中，成为 nanodo 的 o
	p := clamp01((t - 2.9) / 0.75)
	r := 11.0 - 7.0*easeOutCubic(p)
	cy := 15
	oX := 30 + int((74-30)*easeOutCubic(p))
	for deg := 0.0; deg < 360; deg += 2.5 {
		rad := (deg - 90) * math.Pi / 180
		f.px(oX+int(r*math.Cos(rad)), cy+int(r*math.Sin(rad)))
	}

	if t > 3.45 {
		// "nan" + o + "do"
		f.text(8, 26, "nan")
		f.text(8, 84, "do")
	}
	if t > 4.0 {
		tag := "SILICON VALLEY"
		n := int((t - 4.0) / 0.055)
		if n > len(tag) {
			n = len(tag)
		}
		f.text(20, 26, tag[:n])
	}
}

// 方案 6：AI 大写字母 + 一双机器人眼睛。
// A 与 I 由神经网络节点和连线拼出来：节点逐个点亮、连线沿笔画生长，光脉冲顺笔画流动，
// 字母整块加粗闪一下后，右侧一双机器人眼睛亮起、睁开，反复眨眼、左右看，下方打出 nanodo。
var aiNodes = [][2]int{
	// A 左腿（0-5）
	{18, 3}, {15, 8}, {13, 13}, {11, 18}, {9, 23}, {6, 29},
	// A 右腿（6-11）
	{18, 3}, {21, 8}, {23, 13}, {25, 18}, {27, 23}, {30, 29},
	// A 横（12-15）
	{10, 21}, {15, 21}, {20, 21}, {25, 21},
	// I 竖（16-20）
	{44, 4}, {44, 10}, {44, 16}, {44, 22}, {44, 28},
	// I 上下横（21,22 上；23,24 下）
	{40, 4}, {48, 4}, {40, 28}, {48, 28},
}

var aiEdges = [][2]int{
	{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 5}, // A 左腿
	{6, 7}, {7, 8}, {8, 9}, {9, 10}, {10, 11}, // A 右腿
	{12, 13}, {13, 14}, {14, 15}, // A 横
	{16, 17}, {17, 18}, {18, 19}, {19, 20}, // I 竖
	{21, 16}, {16, 22}, {23, 20}, {20, 24}, // I 上下横
}

// linePart 从 (x0,y0) 向 (x1,y1) 画到 p 比例处；thick 0=1 像素、1=2 像素、2=3 像素。
func (f *oledFB) linePart(x0, y0, x1, y1 int, p float64, thick int) {
	dx, dy := x1-x0, y1-y0
	steps := dx
	if steps < 0 {
		steps = -dx
	}
	if dy > steps {
		steps = dy
	}
	if -dy > steps {
		steps = -dy
	}
	if steps == 0 {
		f.px(x0, y0)
		return
	}
	n := int(float64(steps+1)*clamp01(p)) - 1
	for i := 0; i <= n; i++ {
		x := x0 + dx*i/steps
		y := y0 + dy*i/steps
		f.px(x, y)
		f.px(x, y+1)
		if thick >= 2 {
			f.px(x, y-1)
		}
	}
}

// aiPathPoint 返回沿节点折线走到 frac 处的坐标。
func aiPathPoint(idx []int, frac float64) (float64, float64) {
	seg := len(idx) - 1
	lens := make([]float64, seg)
	total := 0.0
	for i := 0; i < seg; i++ {
		dx := float64(aiNodes[idx[i+1]][0] - aiNodes[idx[i]][0])
		dy := float64(aiNodes[idx[i+1]][1] - aiNodes[idx[i]][1])
		lens[i] = math.Hypot(dx, dy)
		total += lens[i]
	}
	d := frac * total
	for i := 0; i < seg; i++ {
		if d <= lens[i] || i == seg-1 {
			q := 0.0
			if lens[i] > 0 {
				q = clamp01(d / lens[i])
			}
			ax := float64(aiNodes[idx[i]][0])
			ay := float64(aiNodes[idx[i]][1])
			bx := float64(aiNodes[idx[i+1]][0])
			by := float64(aiNodes[idx[i+1]][1])
			return ax + (bx-ax)*q, ay + (by-ay)*q
		}
		d -= lens[i]
	}
	last := aiNodes[idx[len(idx)-1]]
	return float64(last[0]), float64(last[1])
}

// bootEye 画一只机器人眼睛：实心圆角方块 + 挖空瞳孔 + 高光；blink 时压成一条横线。
func bootEye(f *oledFB, cx, cy, halfH, pupX int, blink bool) {
	if halfH < 1 {
		halfH = 1
	}
	x0, x1 := cx-11, cx+11
	if blink {
		f.fill(x0, cy, x1, cy+1)
		return
	}
	y0, y1 := cy-halfH, cy+halfH
	f.fill(x0, y0, x1, y1)
	f.clr(x0, y0)
	f.clr(x1, y0)
	f.clr(x0, y1)
	f.clr(x1, y1)
	if halfH < 4 {
		return
	}
	px0, py0 := cx-3+pupX, cy-3
	for y := py0; y <= py0+6; y++ {
		for x := px0; x <= px0+6; x++ {
			f.clr(x, y)
		}
	}
	f.fill(px0+1, py0+1, px0+2, py0+2)
}

func drawBootAI(f *oledFB, t float64) {
	bold := t > 2.26 && t < 2.58
	thick := 1
	if bold {
		thick = 2
	}

	// 连线沿笔画生长，2 像素粗，像大写粗体字
	for i, e := range aiEdges {
		p := clamp01((t - 0.35 - float64(i)*0.045) / 0.38)
		if p <= 0 {
			continue
		}
		a, b := aiNodes[e[0]], aiNodes[e[1]]
		f.linePart(a[0], a[1], b[0], b[1], p, thick)
	}

	// 节点逐个点亮（神经网络节点）
	for i := range aiNodes {
		if t < 0.05+float64(i)*0.03 {
			continue
		}
		n := aiNodes[i]
		f.fill(n[0], n[1], n[0]+1, n[1]+1)
	}

	// 光脉冲顺笔画流动：先快后慢，一直流到收尾
	if t > 1.35 {
		speed := 1.1
		if t > 2.6 {
			speed = 0.55
		}
		paths := []struct {
			idx []int
			off float64
		}{
			{[]int{0, 1, 2, 3, 4, 5}, 0.0},
			{[]int{6, 7, 8, 9, 10, 11}, 0.45},
			{[]int{16, 17, 18, 19, 20}, 0.15},
		}
		for _, pp := range paths {
			frac := math.Mod(t*speed+pp.off, 1.0)
			gx, gy := aiPathPoint(pp.idx, frac)
			x, y := int(math.Round(gx)), int(math.Round(gy))
			f.fill(x, y, x+1, y+1)
		}
	}

	// 数据点从左侧飞入模型
	if t > 1.5 && t < 2.35 {
		for i := 0; i < 4; i++ {
			p := math.Mod((t-1.5)/0.45+float64(i)*0.25, 1.0)
			x := int(-4 + 18*p)
			y := 6 + i*5
			f.px(x, y)
			f.px(x+1, y)
		}
	}

	// 机器人眼睛：先亮一条缝，再撑开，之后反复眨眼、左右看
	if t > 2.52 {
		open := easeOutCubic(clamp01((t - 2.6) / 0.4))
		half := int(math.Round(1 + 7*open))
		blink := (t > 3.24 && t < 3.38) || (t > 3.80 && t < 3.94) || (t > 4.46 && t < 4.60)
		pupX := 0
		if t > 3.6 {
			pupX = int(math.Round(1.6 * math.Sin((t-3.6)*2.0)))
		}
		bootEye(f, 71, 13, half, pupX, blink)
		bootEye(f, 109, 13, half, pupX, blink)
	}

	// 下方打出 nanodo
	if t > 4.0 {
		tag := "nanodo"
		n := int((t - 4.0) / 0.07)
		if n > len(tag) {
			n = len(tag)
		}
		f.text(23, 58, tag[:n])
	}
}
