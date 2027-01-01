//go:build !dot && !spot && !panel

package camera

// The frame developed into NV12 for a hardware video encoder (feature/camstream/h264.go), cropped and scaled
// on the way, as FullYUYV develops it into YUYV for a JPEG encoder.

import (
	"errors"
	"log/slog"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
)

// FullNV12 develops the crop (x0, y0, cw, ch) of the frame, scaled to ow by oh by taking the nearest
// pixel, into NV12: the luma plane at dst[0:] with stride bytes a row, the interleaved chroma plane at
// dst[uvOff:] with the same stride. BT.601 limited range, as H.264 expects by default; the chroma of a
// 2x2 block is taken from its top row's pair. A frame without a picture (Blank) is black. false
// if the crop or the buffer does not fit.
func (f *Frame) FullNV12(dst []byte, stride, uvOff, x0, y0, cw, ch, ow, oh int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := streamed()
	w, h := g.w, g.h
	if ow <= 0 || oh <= 0 || ow%2 != 0 || oh%2 != 0 || stride < ow || uvOff < stride*oh || len(dst) < uvOff+stride*oh/2 {
		return false
	}
	if f.raw == nil {
		if f.rgba == nil {
			return false
		}
		// The black frame a sensor that stopped ends on (the mute): it has to reach the viewer.
		for y := range oh {
			fillBytes(dst[y*stride:y*stride+ow], 16)
		}
		for y := range oh / 2 {
			fillBytes(dst[uvOff+y*stride:uvOff+y*stride+ow], 128)
		}
		return true
	}
	if cw <= 0 || ch <= 0 || x0 < 0 || y0 < 0 || x0+cw > w || y0+ch > h || len(f.raw) < h*rawLine() {
		return false
	}
	luts := f.level().tables()
	img := f.developed
	if img != nil && (img.Rect.Dx() != w || img.Rect.Dy() != h) {
		img = nil
	}
	var raw []byte
	if img == nil {
		raw = f.packed()
	}
	// The source column of each output column, worked out once.
	xs := make([]int, ow)
	for ox := range xs {
		xs[ox] = x0 + ox*cw/ow
	}
	srcRow := func(oy int) int { return y0 + oy*ch/oh }
	bands := runtime.NumCPU()
	var wg sync.WaitGroup
	for b := range bands {
		// Bands of output rows, each an even number of rows so a chroma row is never split.
		oy0, oy1 := (oh*b/bands)&^1, (oh*(b+1)/bands)&^1
		if b == bands-1 {
			oy1 = oh
		}
		if oy0 >= oy1 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var px []uint16
			lo, hi := max(srcRow(oy0)-1, 0), min(srcRow(oy1-1)+2, h)
			if img == nil {
				px = make([]uint16, (hi-lo)*w)
				for y := lo; y < hi; y++ {
					unpackLine(raw[y*g.bpl:(y+1)*g.bpl], px[(y-lo)*w:(y-lo+1)*w])
				}
			}
			row := make([]uint8, w*4)
			for oy := oy0; oy < oy1; oy++ {
				sy := srcRow(oy)
				var rgba []uint8
				if img != nil {
					rgba = img.Pix[sy*img.Stride : sy*img.Stride+w*4]
				} else {
					developRow(row, px, lo, w, h, sy, luts)
					rgba = row
				}
				yl := dst[oy*stride : oy*stride+ow]
				for ox, sx := range xs {
					j := sx * 4
					r, g, b := int32(rgba[j]), int32(rgba[j+1]), int32(rgba[j+2])
					yl[ox] = uint8(((66*r + 129*g + 25*b + 128) >> 8) + 16)
				}
				if oy&1 == 0 {
					uv := dst[uvOff+(oy/2)*stride : uvOff+(oy/2)*stride+ow]
					for ox := 0; ox < ow; ox += 2 {
						j0, j1 := xs[ox]*4, xs[ox+1]*4
						r := (int32(rgba[j0]) + int32(rgba[j1])) / 2
						g := (int32(rgba[j0+1]) + int32(rgba[j1+1])) / 2
						b := (int32(rgba[j0+2]) + int32(rgba[j1+2])) / 2
						uv[ox] = uint8(((-38*r - 74*g + 112*b + 128) >> 8) + 128)
						uv[ox+1] = uint8(((112*r - 94*g - 18*b + 128) >> 8) + 128)
					}
				}
			}
		}()
	}
	wg.Wait()
	return true
}

func fillBytes(b []byte, v byte) {
	for i := range b {
		b[i] = v
	}
}

// GPUNV12 develops the frame on the GPU straight into a video encoder's NV12 buffer (gpu.DevelopNV12),
// as FullNV12 would on the cores, with the same crop and scale. After an error the caller calls FullNV12;
// rest says the GPU itself failed, rather than that there is no helper yet, that it is busy, or that this is
// the black frame of a stopped sensor, which FullNV12 fills.
func (f *Frame) GPUNV12(t gpu.NV12Target) (ok, rest bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.raw == nil {
		return false, false
	}
	g := streamed()
	if t.CW <= 0 || t.CH <= 0 || t.X0 < 0 || t.Y0 < 0 || t.X0+t.CW > g.w || t.Y0+t.CH > g.h || len(f.raw) < g.h*rawLine() {
		return false, false
	}
	raw := gpu.Raw{Pix: f.raw, W: g.w, H: g.h, Line: rawLine(), BlueFirst: sensor.blueFirst, MIPI: mipiRaw}
	if mipiRaw {
		raw.Skip = camssSkip
	}
	err := gpu.DevelopNV12(raw, ahead.tables(f), t)
	if err == nil {
		return true, false
	}
	slog.Debug("camera: gpu nv12", "err", err)
	return false, !errors.Is(err, gpu.ErrNoHelper) && !errors.Is(err, gpu.ErrBusy)
}

const (
	// aheadEvery is how often a frame is measured for the ones after it while the picture stays as bright.
	aheadEvery = 200 * time.Millisecond
	// aheadMost is how old the levels may be that a frame is developed with.
	aheadMost = 500 * time.Millisecond
)

// aheadLevels gives the GPU's frames their levels without the wait for them. Measuring a frame and making
// its tables takes the ThinkSmart View's cores 10 to 18 ms, as long as the GPU then takes to develop it.
// So a frame goes with the levels of the last one measured, and once they are aheadEvery old it is measured
// itself meanwhile, unless one still is. While the light or the exposure changes every frame is (changed):
// at five a second the picture's brightness jumped by 6 to 13 of 255 five times a second until the exposure
// had settled.
type aheadLevels struct {
	mu   sync.Mutex
	busy bool
	at   time.Time // when the frame they are of was taken
	lut  *[3][2048]uint8
	mean float64 // the metered brightness of the frame they are of
}

// changed is whether the metered brightness moved far enough from the measured frame's for levels of its own.
func changed(was, now float64) bool { return math.Abs(now-was) > 2+was/50 }

var ahead aheadLevels

// tables are the levels for f, whose lock is held. The first frame after a pause waits for its own.
func (a *aheadLevels) tables(f *Frame) *[3][2048]uint8 {
	mean := meter(f.raw)
	a.mu.Lock()
	lut, age := a.lut, f.At.Sub(a.at)
	if lut == nil || age < 0 || age > aheadMost {
		a.mu.Unlock()
		lut = f.level().tables()
		a.set(f.At, lut, mean)
		return lut
	}
	start := !a.busy && age > 0 && (age >= aheadEvery || changed(a.mean, mean))
	a.busy = a.busy || start
	a.mu.Unlock()
	if start {
		raw, at := f.raw, f.At // never written to once the frame is out
		go func() {
			lut := stats(raw).tables()
			a.set(at, lut, mean)
			a.mu.Lock()
			a.busy = false
			a.mu.Unlock()
		}()
	}
	return lut
}

// set keeps the newer of two measurements; after a clock that went back, the one just made.
func (a *aheadLevels) set(at time.Time, lut *[3][2048]uint8, mean float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d := a.at.Sub(at); d <= 0 || d > aheadMost {
		a.at, a.lut, a.mean = at, lut, mean
	}
}
