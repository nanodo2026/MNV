package motion

import (
	"testing"
	"time"
)

func TestTenPercentAndTwoFrames(t *testing.T) {
	d := New()
	d.Warmup = 1
	now := time.Now()
	a := make([]byte, 100)
	d.Observe(a, now)
	b := make([]byte, 100)
	for i := 0; i < 9; i++ {
		b[i] = 100
	}
	p, fire := d.Observe(b, now)
	if p != 9 || fire {
		t.Fatal(p, fire)
	}
	c := make([]byte, 100)
	for i := 0; i < 10; i++ {
		c[20+i] = 100
	}
	p, fire = d.Observe(c, now)
	if p < 10 || fire {
		t.Fatal(p, fire)
	}
	p, fire = d.Observe(a, now)
	if p != 10 || !fire {
		t.Fatal(p, fire)
	}
	d.Commit(now)
	_, fire = d.Observe(c, now.Add(time.Second))
	if fire {
		t.Fatal("cooldown ignored")
	}
	_, fire = d.Observe(a, now.Add(31*time.Second))
	if !fire {
		t.Fatal("did not rearm")
	}
}
func TestSmallPixelNoiseAndReset(t *testing.T) {
	d := New()
	d.Warmup = 1
	now := time.Now()
	a := make([]byte, 100)
	d.Observe(a, now)
	b := make([]byte, 100)
	for i := range b {
		b[i] = 24
	}
	p, fire := d.Observe(b, now)
	if p != 0 || fire {
		t.Fatal("pixel threshold ignored")
	}
	d.Reset()
	_, fire = d.Observe(a, now)
	if fire {
		t.Fatal("first frame alarm")
	}
}
