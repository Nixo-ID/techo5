// Package venus drives a V4L2 memory-to-memory video encoder: Qualcomm's Venus on the msm8953
// boards (qcom-venus-encoder; /dev/video7 on the ThinkSmart View), NV12 in, H.264 out.
//
// The structures are laid out for 32-bit ARM, which every Linux build of the daemon is (docs/devices.md);
// elsewhere Open says it is not there (venus_other.go).
package venus

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is what the encoder is asked for.
type Config struct {
	Width, Height int
	FPS           int
	BitrateKbps   int
	GOP           int // frames from one key frame to the next
}

// ErrNotHere is Open on a build or a board without the encoder.
var ErrNotHere = errors.New("venus: no hardware video encoder")

// ErrBusy is Frame with every picture buffer at the encoder.
var ErrBusy = errors.New("venus: no free picture buffer")

// Picture is one of the encoder's picture buffers, NV12, lent out to be filled: luma from Mem[0], chroma
// from Mem[UVOff], Stride bytes a row in both. It goes back by Submit or Discard, once.
//
// DMABuf is the same buffer as a dmabuf (VIDIOC_EXPBUF),
// -1 where the kernel would not export it, for the GPU to draw the picture into where it is; Slot is the
// buffer's index and Epoch the encoder's (every Open a new one), so a dmabuf is handed to the GPU helper
// once for each encoder. The descriptor stays the encoder's: closed by Close.
type Picture struct {
	Mem           []byte
	Stride, UVOff int
	DMABuf        int
	Slot          int
	Epoch         uint64
	submit        func(time.Duration) error
	discard       func()
}

// Submit hands the picture to the encoder with its timestamp.
func (p *Picture) Submit(ts time.Duration) error { return p.submit(ts) }

// Discard gives the buffer back unused.
func (p *Picture) Discard() { p.discard() }

// Find is the encoder's video node, or "".
func Find() string {
	ms, _ := filepath.Glob("/sys/class/video4linux/video*/name")
	for _, m := range ms {
		b, err := os.ReadFile(m)
		if err == nil && strings.TrimSpace(string(b)) == "qcom-venus-encoder" {
			return "/dev/" + filepath.Base(filepath.Dir(m))
		}
	}
	return ""
}
