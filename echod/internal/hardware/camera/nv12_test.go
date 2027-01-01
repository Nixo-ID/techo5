//go:build !dot && !spot && !panel

package camera

import (
	"image"
	"testing"
)

// The black frame of a sensor that stopped comes out black over whatever the buffer held, rows'
// padding untouched; a frame with nothing in it, or a buffer too small, is refused.
func TestBlankNV12(t *testing.T) {
	const w, h, stride = 16, 8, 32
	uv := stride * 32
	dst := make([]byte, uv+stride*h/2)
	for i := range dst {
		dst[i] = 200
	}
	f := &Frame{rgba: image.NewRGBA(image.Rect(0, 0, 4, 4))}
	if !f.FullNV12(dst, stride, uv, 0, 0, w, h, w, h) {
		t.Fatal("the black frame was refused")
	}
	if dst[0] != 16 || dst[(h-1)*stride+w-1] != 16 || dst[uv] != 128 || dst[uv+(h/2-1)*stride+w-1] != 128 || dst[w] != 200 {
		t.Error("not black")
	}
	if (&Frame{}).FullNV12(dst, stride, uv, 0, 0, w, h, w, h) || f.FullNV12(dst[:uv], stride, uv, 0, 0, w, h, w, h) {
		t.Error("took a frame with no picture, or a buffer too small")
	}
}
