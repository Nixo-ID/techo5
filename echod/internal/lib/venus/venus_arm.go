//go:build linux && arm

package venus

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	bufCapMP = 9  // V4L2_BUF_TYPE_VIDEO_CAPTURE_MPLANE: the coded stream
	bufOutMP = 10 // V4L2_BUF_TYPE_VIDEO_OUTPUT_MPLANE: the pictures
	memMMAP  = 1

	vSFMT      = 0xC0CC5605
	vGFMT      = 0xC0CC5604
	vREQBUFS   = 0xC0145608
	vQUERYBUF  = 0xC0445609
	vQBUF      = 0xC044560F
	vDQBUF     = 0xC0445611
	vSTREAMON  = 0x40045612
	vSTREAMOFF = 0x40045613
	vSPARM     = 0xC0CC5616
	vSCTRL     = 0xC008561C
	vEXPBUF    = 0xC0405610 // VIDIOC_EXPBUF, struct v4l2_exportbuffer (64 bytes)

	fourNV12 = 0x3231564E
	fourH264 = 0x34363248

	cidGOP         = 0x009909CB
	cidBitrateMode = 0x009909CE
	cidBitrate     = 0x009909CF
	cidForceKey    = 0x009909E5
	cidH264Level   = 0x00990A67
	cidH264Profile = 0x00990A6B

	levelFor30 = 11 // V4L2_MPEG_VIDEO_H264_LEVEL_4_0
	level51    = 15
	profMain   = 2 // V4L2_MPEG_VIDEO_H264_PROFILE_MAIN

	nIn, nOut = 4, 4
)

type format struct {
	Type uint32
	Raw  [200]byte
}

type reqbufs struct {
	Count, Type, Memory, Caps uint32
	Flags                     uint8
	Res                       [3]uint8
}

type plane struct {
	Bytesused, Length, MemOffset, DataOffset uint32
	Reserved                                 [11]uint32
}

type buffer struct {
	Index, Type, Bytesused, Flags, Field uint32
	TsSec, TsUsec                        uint32
	Timecode                             [16]byte
	Sequence, Memory                     uint32
	Planes                               *plane // 32-bit, as the kernel has it; a pointer so the runtime sees it
	Length, Reserved2, ReqFD             uint32
}

type mbuf struct {
	mem    []byte
	planes [1]plane
	dmabuf int // the buffer exported as a dmabuf, or -1 (pictures only)
}

// exportbuf is struct v4l2_exportbuffer.
type exportbuf struct {
	Type, Index, Plane, Flags uint32
	FD                        int32
	Reserved                  [11]uint32
}

// epochs numbers the encoders opened, for Picture.Epoch.
var epochs atomic.Uint64

// export gives each picture buffer a dmabuf; one the kernel will not export is left at -1, and that
// picture is then filled on the cores only.
func (e *Encoder) export() {
	for i, m := range e.ins {
		x := exportbuf{Type: bufOutMP, Index: uint32(i), Flags: syscall.O_CLOEXEC | syscall.O_RDWR}
		if err := ioctl(e.fd, vEXPBUF, unsafe.Pointer(&x)); err != nil {
			slog.Debug("venus: picture buffer not exported", "index", i, "err", err)
			continue
		}
		m.dmabuf = int(x.FD)
	}
}

// Encoder is one open encoder, used from one goroutine but ForceKey.
type Encoder struct {
	fd        int
	cfg       Config
	stride    int
	uvOff     int
	inSize    uint32
	ins, outs []*mbuf
	free      []int
	forceKey  atomic.Bool
	epoch     uint64
	pmRelease func() // runtime suspend held off while open (pmhold.go)
}

func ioctl(fd int, req uintptr, p unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(p)); e != 0 {
		return e
	}
	return nil
}

func (e *Encoder) ctrl(id uint32, v int32) error {
	c := struct {
		ID    uint32
		Value int32
	}{id, v}
	return ioctl(e.fd, vSCTRL, unsafe.Pointer(&c))
}

func setFmt(fd int, typ, w, h, pix, size uint32) (bpl, sizeimage uint32, err error) {
	f := format{Type: typ}
	le := binary.LittleEndian
	le.PutUint32(f.Raw[0:], w)
	le.PutUint32(f.Raw[4:], h)
	le.PutUint32(f.Raw[8:], pix)
	le.PutUint32(f.Raw[12:], 1) // V4L2_FIELD_NONE
	le.PutUint32(f.Raw[20:], size)
	f.Raw[180] = 1 // one plane
	if err = ioctl(fd, vSFMT, unsafe.Pointer(&f)); err != nil {
		return
	}
	g := format{Type: typ}
	if err = ioctl(fd, vGFMT, unsafe.Pointer(&g)); err != nil {
		return
	}
	if le.Uint32(g.Raw[0:]) != w || le.Uint32(g.Raw[4:]) != h {
		return 0, 0, fmt.Errorf("venus: %dx%d asked, %dx%d given", w, h, le.Uint32(g.Raw[0:]), le.Uint32(g.Raw[4:]))
	}
	return le.Uint32(g.Raw[24:]), le.Uint32(g.Raw[20:]), nil
}

func (e *Encoder) alloc(typ uint32, n uint32) ([]*mbuf, error) {
	r := reqbufs{Count: n, Type: typ, Memory: memMMAP}
	if err := ioctl(e.fd, vREQBUFS, unsafe.Pointer(&r)); err != nil {
		return nil, fmt.Errorf("venus: buffers: %w", err)
	}
	var out []*mbuf
	for i := uint32(0); i < r.Count; i++ {
		m := &mbuf{dmabuf: -1}
		b := buffer{Index: i, Type: typ, Memory: memMMAP, Planes: &m.planes[0], Length: 1}
		if err := ioctl(e.fd, vQUERYBUF, unsafe.Pointer(&b)); err != nil {
			unmap(out)
			return nil, fmt.Errorf("venus: buffer: %w", err)
		}
		mem, err := syscall.Mmap(e.fd, int64(m.planes[0].MemOffset), int(m.planes[0].Length), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			unmap(out)
			return nil, fmt.Errorf("venus: mmap: %w", err)
		}
		m.mem = mem
		out = append(out, m)
	}
	return out, nil
}

func unmap(ms []*mbuf) {
	for _, m := range ms {
		if m.mem != nil {
			_ = syscall.Munmap(m.mem)
			m.mem = nil
		}
		if m.dmabuf >= 0 {
			_ = syscall.Close(m.dmabuf)
			m.dmabuf = -1
		}
	}
}

func (e *Encoder) qbuf(typ uint32, i int, m *mbuf, used uint32, ts time.Duration) error {
	m.planes[0].Bytesused = used
	b := buffer{Index: uint32(i), Type: typ, Memory: memMMAP, Planes: &m.planes[0], Length: 1,
		TsSec: uint32(ts / time.Second), TsUsec: uint32(ts % time.Second / time.Microsecond)}
	return ioctl(e.fd, vQBUF, unsafe.Pointer(&b))
}

// dqbuf takes a buffer back: b as the kernel filled it in, p its one plane.
func (e *Encoder) dqbuf(typ uint32) (b buffer, p plane, err error) {
	pl := new(plane)
	b = buffer{Type: typ, Memory: memMMAP, Planes: pl, Length: 1}
	if err := ioctl(e.fd, vDQBUF, unsafe.Pointer(&b)); err != nil {
		return b, plane{}, err
	}
	return b, *pl, nil
}

// Open starts the encoder at dev for cfg.
func Open(dev string, cfg Config) (*Encoder, error) {
	if dev == "" {
		return nil, ErrNotHere
	}
	release := pmHold(dev) // before the first command: see pmhold.go
	fd, err := syscall.Open(dev, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		release()
		return nil, err
	}
	e := &Encoder{fd: fd, cfg: cfg, pmRelease: release}
	ok := false
	defer func() {
		if !ok {
			_ = e.Close()
		}
	}()
	w, h := uint32(cfg.Width), uint32(cfg.Height)
	if _, _, err := setFmt(fd, bufCapMP, w, h, fourH264, 2<<20); err != nil {
		return nil, fmt.Errorf("venus: coded format: %w", err)
	}
	bpl, isize, err := setFmt(fd, bufOutMP, w, h, fourNV12, 0)
	if err != nil {
		return nil, fmt.Errorf("venus: picture format: %w", err)
	}
	e.stride, e.inSize = int(bpl), isize
	e.uvOff = int(bpl) * int((h+31)&^31)
	var sp [204]byte
	binary.LittleEndian.PutUint32(sp[0:], bufOutMP)
	binary.LittleEndian.PutUint32(sp[12:], 1)
	binary.LittleEndian.PutUint32(sp[16:], uint32(cfg.FPS))
	if err := ioctl(fd, vSPARM, unsafe.Pointer(&sp[0])); err != nil {
		slog.Warn("venus: frame rate not set", "err", err)
	}
	level := int32(levelFor30)
	if cfg.Width*cfg.Height > 1280*1024 || cfg.FPS > 30 {
		level = level51
	}
	for _, c := range []struct {
		id   uint32
		v    int32
		name string
	}{
		{cidH264Profile, profMain, "profile"}, {cidH264Level, level, "level"},
		{cidBitrateMode, 0, "bitrate mode"}, {cidBitrate, int32(cfg.BitrateKbps) * 1000, "bitrate"},
		{cidGOP, int32(cfg.GOP), "key frame interval"},
	} {
		if err := e.ctrl(c.id, c.v); err != nil {
			slog.Warn("venus: control not set", "control", c.name, "value", c.v, "err", err)
		}
	}
	if e.ins, err = e.alloc(bufOutMP, nIn); err != nil {
		return nil, err
	}
	if e.outs, err = e.alloc(bufCapMP, nOut); err != nil {
		return nil, err
	}
	for i, m := range e.outs {
		if err := e.qbuf(bufCapMP, i, m, 0, 0); err != nil {
			return nil, fmt.Errorf("venus: queue: %w", err)
		}
	}
	for _, t := range []uint32{bufOutMP, bufCapMP} {
		tt := t
		if err := ioctl(fd, vSTREAMON, unsafe.Pointer(&tt)); err != nil {
			return nil, fmt.Errorf("venus: start: %w", err)
		}
	}
	for i := range e.ins {
		e.free = append(e.free, i)
	}
	e.epoch = epochs.Add(1)
	e.export()
	ok = true
	slog.Info("venus: encoder on", "width", cfg.Width, "height", cfg.Height, "fps", cfg.FPS, "kbps", cfg.BitrateKbps, "gop", cfg.GOP)
	return e, nil
}

// reclaim takes back the pictures the encoder is done with.
func (e *Encoder) reclaim() error {
	for {
		b, _, err := e.dqbuf(bufOutMP)
		if errors.Is(err, syscall.EAGAIN) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("venus: picture back: %w", err)
		}
		if b.Index >= uint32(len(e.ins)) {
			return fmt.Errorf("venus: picture %d of %d back", b.Index, len(e.ins))
		}
		e.free = append(e.free, int(b.Index))
	}
}

// Frame is the next free picture buffer, to fill and Submit or to Discard. ErrBusy when all are with the
// encoder; any other error means the encoder is to be closed.
func (e *Encoder) Frame() (*Picture, error) {
	if err := e.reclaim(); err != nil {
		return nil, err
	}
	if len(e.free) == 0 {
		return nil, ErrBusy
	}
	i := e.free[0]
	e.free = e.free[1:]
	done := false
	p := &Picture{Mem: e.ins[i].mem, Stride: e.stride, UVOff: e.uvOff, DMABuf: e.ins[i].dmabuf, Slot: i, Epoch: e.epoch}
	p.discard = func() {
		if !done {
			done = true
			e.free = append(e.free, i)
		}
	}
	p.submit = func(ts time.Duration) error {
		if done {
			return errors.New("venus: a picture handed over twice")
		}
		if e.forceKey.Swap(false) {
			if err := e.ctrl(cidForceKey, 1); err != nil {
				slog.Debug("venus: key frame not forced", "err", err)
			}
		}
		if err := e.qbuf(bufOutMP, i, e.ins[i], e.inSize, ts); err != nil {
			p.discard()
			return fmt.Errorf("venus: picture: %w", err)
		}
		done = true
		return nil
	}
	return p, nil
}

const (
	flagError = 0x40 // V4L2_BUF_FLAG_ERROR: what is in the buffer is no good
)

// Coded is the next piece of the coded stream (Annex B) and the timestamp of its picture, waiting up to
// wait for it; nil when none came. An error means the encoder is to be closed.
func (e *Encoder) Coded(wait time.Duration) ([]byte, time.Duration, error) {
	until := time.Now().Add(wait)
	for empty := 0; ; {
		b, p, err := e.dqbuf(bufCapMP)
		if errors.Is(err, syscall.EAGAIN) {
			if !time.Now().Before(until) {
				return nil, 0, nil
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("venus: coded: %w", err)
		}
		if b.Index >= uint32(len(e.outs)) {
			return nil, 0, fmt.Errorf("venus: coded buffer %d of %d", b.Index, len(e.outs))
		}
		i := int(b.Index)
		var out []byte
		if off, end := int(p.DataOffset), int(p.Bytesused); b.Flags&flagError == 0 && off < end && end <= len(e.outs[i].mem) {
			out = append(out, e.outs[i].mem[off:end]...)
		}
		if err := e.qbuf(bufCapMP, i, e.outs[i], 0, 0); err != nil {
			return nil, 0, fmt.Errorf("venus: requeue: %w", err)
		}
		if out != nil {
			return out, time.Duration(b.TsSec)*time.Second + time.Duration(b.TsUsec)*time.Microsecond, nil
		}
		// One bad picture is passed over; an encoder that gives back nothing else has failed.
		if empty++; empty > nOut {
			return nil, 0, errors.New("venus: coded buffers come back empty")
		}
	}
}

// ForceKey asks for a key frame at the next picture: a new viewer starts on one.
func (e *Encoder) ForceKey() { e.forceKey.Store(true) }

// Close stops the encoder and gives its buffers back.
func (e *Encoder) Close() error {
	if e.fd < 0 {
		return nil
	}
	for _, t := range []uint32{bufOutMP, bufCapMP} {
		tt := t
		_ = ioctl(e.fd, vSTREAMOFF, unsafe.Pointer(&tt))
	}
	unmap(e.ins)
	unmap(e.outs)
	err := syscall.Close(e.fd)
	e.fd = -1
	if e.pmRelease != nil {
		e.pmRelease() // after the session is gone: runtime PM may have the devices again
		e.pmRelease = nil
	}
	slog.Info("venus: encoder off")
	return err
}
