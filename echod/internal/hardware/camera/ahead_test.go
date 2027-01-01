//go:build !dot && !spot && !panel

package camera

import (
	"testing"
	"time"
)

// A frame goes with the levels of the last one measured; the first one, and one after a pause, with
// its own.
func TestAheadLevels(t *testing.T) {
	bright := make([]byte, len(benchRaw))
	for i := range bright {
		bright[i] = benchRaw[i] | 0x80
	}
	want := func(raw []byte) [3][2048]uint8 { return *stats(raw).tables() }
	dark, light := want(benchRaw), want(bright)
	if dark == light {
		t.Fatal("the two frames have the same levels: the test shows nothing")
	}
	var a aheadLevels
	idle := func() {
		for range 2000 {
			a.mu.Lock()
			busy := a.busy
			a.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("still measuring")
	}
	t0 := time.Now()
	frame := func(raw []byte, after time.Duration) [3][2048]uint8 {
		got := *a.tables(&Frame{raw: raw, At: t0.Add(after)})
		idle()
		return got
	}
	for i, c := range []struct {
		raw   []byte
		after time.Duration
		want  [3][2048]uint8
	}{
		{benchRaw, 0, dark},
		{bright, 33 * time.Millisecond, dark}, // the light came on: measured at once, for the ones after it
		{bright, 66 * time.Millisecond, light},
		{benchRaw, 100 * time.Millisecond, light}, // and off
		{benchRaw, 133 * time.Millisecond, dark},
		{bright, 5 * time.Second, light}, // a pause: its own
		{benchRaw, time.Second, dark},    // the clock went back: its own
		{bright, 1033 * time.Millisecond, dark},
		{bright, 1066 * time.Millisecond, light},
	} {
		if got := frame(c.raw, c.after); got != c.want {
			t.Errorf("frame %d: other levels than wanted", i)
		}
	}
}

// While the picture stays as bright five frames a second are measured, and every one once it does not.
func TestAheadEvery(t *testing.T) {
	var a aheadLevels
	t0 := time.Now()
	measured := func(raw []byte, after time.Duration) bool {
		at := t0.Add(after)
		a.tables(&Frame{raw: raw, At: at})
		for range 2000 {
			a.mu.Lock()
			busy, is := a.busy, a.at.Equal(at)
			a.mu.Unlock()
			if !busy {
				return is
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("still measuring")
		return false
	}
	n := 0
	for i := range 31 {
		if measured(benchRaw, time.Duration(i)*time.Second/30) {
			n++
		}
	}
	if n < 5 || n > 6 {
		t.Errorf("%d of a second's frames measured, want 5 or 6", n)
	}
	bright := make([]byte, len(benchRaw))
	for i := range bright {
		bright[i] = benchRaw[i] | 0x80
	}
	if !measured(bright, 1033*time.Millisecond) || measured(bright, 1066*time.Millisecond) {
		t.Error("the light came on: want that frame measured and not the next")
	}
	for _, c := range []struct {
		was, now float64
		want     bool
	}{{100, 103, false}, {100, 105, true}, {100, 95, true}, {0, 1, false}, {500, 508, false}, {500, 515, true}} {
		if changed(c.was, c.now) != c.want {
			t.Errorf("changed(%v, %v) is not %v", c.was, c.now, c.want)
		}
	}
}
