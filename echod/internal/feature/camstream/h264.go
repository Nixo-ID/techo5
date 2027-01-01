//go:build !dot && !spot && !panel

package camstream

// On the msm8953 boards (the ThinkSmart View, the Lenovo Smart Display 8) the stream can be H.264 from the
// SoC's Venus encoder (lib/venus) rather than JPEGs from a core. Each frame is developed straight into the
// encoder's picture buffer as NV12, by the GPU (camera.Frame.GPUNV12) or else by the cores (FullNV12); RTSP
// carries it as RFC 6184 and ONVIF calls it H264. The JPEG pictures stay for snapshots and the camera
// pages. Off unless h264Switch is there when the daemon starts.

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/hardware/camera"
	"github.com/HuskerMinion/techo5/echod/internal/hardware/gpu"
	"github.com/HuskerMinion/techo5/echod/internal/layout"
	"github.com/HuskerMinion/techo5/echod/internal/lib/venus"
)

// h264Switch turns the H.264 stream on by being there.
const h264Switch = "/data/misc/techo5/camera-h264"

var venusDev = func() string {
	if !layout.ThinkSmartKernel() {
		return ""
	}
	if _, err := os.Stat(h264Switch); err != nil {
		return ""
	}
	return venus.Find()
}()

// h264Active is whether the stream is H.264 now.
func h264Active() bool { return venusDev != "" }

// keyWanted is a new viewer asking the encoder for a key frame.
var keyWanted atomic.Bool

func wantKey() { keyWanted.Store(true) }

const (
	// encoderRetry is how long an encoder that failed is left alone.
	encoderRetry = 5 * time.Second
	// busyMost is how many frames in a row may find every picture buffer with the encoder before it is
	// taken for stuck: a second's worth.
	busyMost = 30
	// sensorHalf is half a frame of the sensor's 30 a second.
	sensorHalf = time.Second / 60
	// idleClose is how long the encoder is kept open with no frame from the camera. Venus left open with no
	// input for 15 s or more faults at its next command (Err_Fatal VenusCoreCtrl_AhbVbifErrorIRQ, seen 3 of 3
	// times on a ThinkSmart View, never with frames flowing), so a camera that stops for a while (a black frame,
	// then nothing) gets its encoder closed and its viewers let go, as the lens cover does: they come back
	// to a new stream (and a 503 while the camera stays off) rather than an encoder restarted under their
	// decoder.
	idleClose = 2 * time.Second
	// gpuRestFor is how long frames go the cores' way after the GPU failed one.
	gpuRestFor = time.Minute
	// picturesEvery is how often the pictures made are summed up in the log, while there are any.
	picturesEvery = time.Minute
)

// picTimes sums up the pictures given to the encoder: how many the GPU and the cores developed, and how
// long that took, the wait for the GPU's other work included.
type picTimes struct {
	since             time.Time
	gpu, cores, over  int // over: longer than the time to the sensor's next frame
	gpuSum, coresSum  time.Duration
	gpuMost, coreMost time.Duration
}

func (t *picTimes) add(took time.Duration, byGPU bool) {
	if t.gpu+t.cores == 0 {
		t.since = time.Now()
	}
	if byGPU {
		t.gpu++
		t.gpuSum += took
		t.gpuMost = max(t.gpuMost, took)
	} else {
		t.cores++
		t.coresSum += took
		t.coreMost = max(t.coreMost, took)
	}
	if took > 2*sensorHalf {
		t.over++
	}
	if time.Since(t.since) >= picturesEvery {
		t.say()
	}
}

func (t *picTimes) say() {
	if t.gpu+t.cores == 0 {
		return
	}
	ms := func(d time.Duration, n int) float64 {
		return float64((d / time.Duration(max(n, 1))).Microseconds()) / 1000
	}
	slog.Info("camera streaming: pictures", "seconds", int(time.Since(t.since).Seconds()),
		"gpu", t.gpu, "gpu_mean_ms", ms(t.gpuSum, t.gpu), "gpu_worst_ms", ms(t.gpuMost, 1),
		"cores", t.cores, "cores_mean_ms", ms(t.coresSum, t.cores), "cores_worst_ms", ms(t.coreMost, 1), "over_33ms", t.over)
	*t = picTimes{}
}

// h264Turn is one pump at a time at the encoder: the next waits until the last has closed its own.
var h264Turn sync.Mutex

// h264Pump is a running stream: the encoder and what goes with it. One goroutine's.
type h264Pump struct {
	f        *Feature
	stop     <-chan struct{}
	enc      *venus.Encoder
	params   paramSets
	failedAt time.Time
	gpuRest  time.Time // until when frames are developed on the cores, after the GPU failed one
	busy     int
	times    picTimes
	start    time.Time
	due      time.Time
	sentAt   time.Duration           // the time of the last picture given to the viewers
	lastIn   time.Time               // when the camera last gave a frame
	behind   map[chan streamPic]bool // viewers that lost pictures and wait for a key frame
}

// pumpH264 is pump for the hardware encoder.
func (f *Feature) pumpH264(frames <-chan frame, stop <-chan struct{}) {
	h264Turn.Lock()
	defer h264Turn.Unlock()
	raw := make(chan *camera.Frame, 1)
	defer camera.Get().Frames.Listen(func(fr *camera.Frame) {
		// The newest only. Frames come from one goroutine, so after making room there is room.
		select {
		case raw <- fr:
			return
		default:
		}
		select {
		case <-raw:
		default:
		}
		select {
		case raw <- fr:
		default:
		}
	})()
	p := &h264Pump{f: f, stop: stop, start: time.Now(), behind: map[chan streamPic]bool{}}
	defer p.close()
	idle := time.NewTicker(idleClose / 2)
	defer idle.Stop()
	for {
		if stopped(stop) {
			return
		}
		select {
		case <-stop:
			return
		case <-idle.C:
			p.idleCheck(time.Now())
		case fr := <-raw:
			p.take(fr)
		case _, ok := <-frames:
			if ok {
				continue // the same pictures, by way of the JPEG pump's channel
			}
			// The camera stopped by itself. Its last frame may still wait here, the mute's black one.
			select {
			case fr := <-raw:
				p.take(fr)
			default:
			}
			f.startOver(stop)
			return
		}
	}
}

// idleCheck closes an open encoder the camera has given nothing for idleClose, and ends its viewers
// (see idleClose).
func (p *h264Pump) idleCheck(now time.Time) {
	if p.enc == nil || p.lastIn.IsZero() || now.Sub(p.lastIn) < idleClose {
		return
	}
	slog.Info("camera streaming: no frames from the camera, the hardware encoder is closed and viewers let go",
		"for", now.Sub(p.lastIn).Round(time.Millisecond))
	p.close()
	p.f.startOver(p.stop)
}

// take is picture, with the encoder closed when it failed, and a black frame seen through.
func (p *h264Pump) take(fr *camera.Frame) {
	p.lastIn = time.Now()
	from := time.Since(p.start)
	if fr.Blank() {
		wantKey() // so that a viewer waiting for a key frame gets it too
	}
	if err := p.picture(fr); err != nil {
		slog.Warn("camera streaming: the hardware encoder is started over", "err", err)
		p.close()
		p.failedAt = time.Now()
	}
	if fr.Blank() {
		p.blackSince(from)
	}
}

// blackSince ends the viewers unless a picture from from on went out to them. The camera stopping for the mute
// or the cover sends one black frame and nothing after it: if the encoder was down or stuck just then, they
// would be left looking at the room.
func (p *h264Pump) blackSince(from time.Duration) {
	if p.sentAt >= from.Truncate(time.Microsecond) {
		return
	}
	slog.Warn("camera streaming: the camera stopped and its black picture did not go out, viewers let go")
	p.f.startOver(p.stop)
}

func (p *h264Pump) close() {
	if p.enc != nil {
		p.times.say()
		_ = p.enc.Close()
		// After it, so that a slow helper does not keep an idle encoder open (see idleClose). The helper's
		// images of its buffers would keep their contiguous memory; the next encoder opens after this.
		gpu.DropNV12()
		p.enc = nil
	}
}

// picture takes one frame from the camera through the encoder to the viewers. An error means the encoder
// is no good any more.
func (p *h264Pump) picture(fr *camera.Frame) error {
	if p.enc == nil {
		if !p.failedAt.IsZero() && time.Since(p.failedAt) < encoderRetry {
			return nil
		}
		e, err := venus.Open(venusDev, venus.Config{Width: h264.w, Height: h264.h, FPS: h264.fps, BitrateKbps: h264.kbps, GOP: h264.gop})
		if err != nil {
			return err
		}
		p.enc, p.params, p.busy = e, paramSets{}, 0
	}
	// Paced against a running deadline, not the last frame taken: the sensor gives 30 a second, and 25 is
	// five of every six of them rather than every other one. The black frame of a sensor that stopped is
	// never passed over: none follows it.
	blank := fr.Blank()
	interval := time.Second / time.Duration(h264.fps)
	now := time.Now()
	if p.due.IsZero() || now.Sub(p.due) > interval {
		p.due = now // the first, or fell behind: the count starts here
	}
	if !blank && now.Before(p.due.Add(-sensorHalf)) {
		return nil
	}
	p.due = p.due.Add(interval)
	if err := p.drain(0); err != nil {
		return err
	}
	if err := p.encode(fr, now); err != nil {
		return err
	}
	// The encoder hands a picture back a frame or so later: take what is ready, without holding up the
	// next frame from the camera.
	if err := p.drain(5 * time.Millisecond); err != nil || !blank {
		return err
	}
	// Nothing comes after the black frame to push it through, so it goes in a few times and is waited for.
	for range 3 {
		if stopped(p.stop) {
			return nil
		}
		if err := p.encode(fr, time.Now()); err != nil {
			return err
		}
		if err := p.drain(interval); err != nil {
			return err
		}
	}
	return nil
}

// encode develops a frame into the encoder's next picture and hands it over.
func (p *h264Pump) encode(fr *camera.Frame, now time.Time) error {
	pic, err := p.enc.Frame()
	if errors.Is(err, venus.ErrBusy) {
		if p.busy++; p.busy >= busyMost {
			return errors.New("the encoder keeps every picture")
		}
		return nil
	}
	if err != nil {
		return err
	}
	p.busy = 0
	// The GPU first: it develops the frame into the picture where it is. Where it
	// cannot, the cores do, and after a failure of its own the GPU is left alone for gpuRestFor, so a path
	// that fails costs a frame a minute at most.
	began := time.Now()
	onGPU := false
	if pic.DMABuf >= 0 && !now.Before(p.gpuRest) {
		var rest bool
		onGPU, rest = fr.GPUNV12(gpu.NV12Target{
			DMABuf: pic.DMABuf, Slot: pic.Slot, Epoch: pic.Epoch, Stride: pic.Stride, UVOff: pic.UVOff,
			X0: h264.x0, Y0: h264.y0, CW: h264.w, CH: h264.h, W: h264.w, H: h264.h})
		if rest {
			p.gpuRest = now.Add(gpuRestFor)
		}
	}
	if !onGPU && !fr.FullNV12(pic.Mem, pic.Stride, pic.UVOff, h264.x0, h264.y0, h264.w, h264.h, h264.w, h264.h) {
		pic.Discard() // what is in the buffer is some older picture
		return nil
	}
	p.times.add(time.Since(began), onGPU)
	if keyWanted.Swap(false) {
		p.enc.ForceKey()
	}
	return pic.Submit(now.Sub(p.start))
}

// drain hands what the encoder has ready on to the viewers, waiting up to wait for the first of it.
func (p *h264Pump) drain(wait time.Duration) error {
	for {
		b, at, err := p.enc.Coded(wait)
		if err != nil || b == nil {
			return err
		}
		wait = 0
		if au := p.params.accessUnit(b, at); len(au.nals) > 0 {
			p.deliver(au)
		}
	}
}

// deliver gives an access unit to every viewer, never waiting for one. A viewer a whole buffer behind
// loses what it had waiting, and gets nothing more until the key frame asked for: what follows a lost
// picture cannot be decoded without it.
func (p *h264Pump) deliver(au h264AU) {
	f := p.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if stopped(p.stop) {
		return // the viewers there now are the next pump's
	}
	p.sentAt = au.at
	for ch := range p.behind {
		if _, there := f.subs[ch]; !there {
			delete(p.behind, ch)
		}
	}
	for ch := range f.subs {
		if p.behind[ch] {
			if !au.key {
				continue
			}
			delete(p.behind, ch)
		}
		select {
		case ch <- au:
			continue
		default:
		}
		for emptied := false; !emptied; {
			select {
			case <-ch:
			default:
				emptied = true
			}
		}
		p.behind[ch] = true
		wantKey()
	}
}

// subBuffer is how many pictures wait for one viewer: an access unit dropped spoils the frames that
// follow it, so H.264 gets a second's worth.
func subBuffer() int {
	if h264Active() {
		return 32
	}
	return 1
}

// startOver ends every viewer there is and the pump that feeds them, in one step as far as subscribe is
// concerned: whoever comes after gets a pump of their own. A pump that
// ends its own viewers gives its stop, and does nothing once it has been stopped: the viewers are not its.
func (f *Feature) startOver(own <-chan struct{}) {
	f.startMu.Lock()
	if own != nil && stopped(own) {
		f.startMu.Unlock()
		return
	}
	f.mu.Lock()
	conns := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	for ch := range f.subs {
		delete(f.subs, ch)
		close(ch)
	}
	end := f.stopPic
	f.stopPic = nil
	f.mu.Unlock()
	if end != nil {
		end()
	}
	f.startMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	f.Changed.Emit(struct{}{})
}
