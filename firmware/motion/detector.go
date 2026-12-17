package motion

import "time"

// Detector compares consecutive 8-bit grayscale frames, not semantic objects.
type Detector struct {
	Threshold      float64
	Delta          int
	Required       int
	Warmup         int
	Cooldown       time.Duration
	previous       []byte
	frames, streak int
	lastEvent      time.Time
}

func New() *Detector {
	return &Detector{Threshold: 10, Delta: 25, Required: 2, Warmup: 5, Cooldown: 30 * time.Second}
}
func (d *Detector) Reset() { d.previous = nil; d.frames = 0; d.streak = 0 }
func (d *Detector) Observe(frame []byte, now time.Time) (percent float64, trigger bool) {
	if len(frame) == 0 {
		return 0, false
	}
	d.frames++
	if len(d.previous) != len(frame) {
		d.previous = append([]byte(nil), frame...)
		return 0, false
	}
	changed := 0
	for i, p := range frame {
		delta := int(p) - int(d.previous[i])
		if delta < 0 {
			delta = -delta
		}
		if delta >= d.Delta {
			changed++
		}
	}
	copy(d.previous, frame)
	percent = float64(changed) * 100 / float64(len(frame))
	if d.frames <= d.Warmup {
		d.streak = 0
		return percent, false
	}
	if percent >= d.Threshold {
		d.streak++
	} else {
		d.streak = 0
	}
	trigger = d.streak >= d.Required && (d.lastEvent.IsZero() || now.Sub(d.lastEvent) >= d.Cooldown)
	return
}

// Commit only after a report has entered the connected MQTT channel.
func (d *Detector) Commit(now time.Time) { d.lastEvent = now; d.streak = 0 }
