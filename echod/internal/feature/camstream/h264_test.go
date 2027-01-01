//go:build !dot && !spot && !panel

package camstream

import (
	"net"
	"testing"
	"time"
)

// A viewer a whole buffer behind loses it and starts again on a key frame, without holding the
// others up; and a pump told to stop sends to nobody.
func TestH264Deliver(t *testing.T) {
	slow, quick := make(chan streamPic, 2), make(chan streamPic, 8)
	f := &Feature{subs: map[chan streamPic]struct{}{slow: {}, quick: {}}}
	stop := make(chan struct{})
	p := &h264Pump{f: f, stop: stop, behind: map[chan streamPic]bool{}}
	n := [][]byte{{0x41}}
	keyWanted.Store(false)
	for range 4 {
		p.deliver(h264AU{nals: n})
	}
	if len(slow) != 0 || len(quick) != 4 || !keyWanted.Load() {
		t.Fatalf("slow has %d, quick %d, key wanted %v", len(slow), len(quick), keyWanted.Load())
	}
	p.deliver(h264AU{nals: n, key: true})
	p.deliver(h264AU{nals: n})
	if len(slow) != 2 || !(<-slow).(keyed).Key() {
		t.Errorf("the slow viewer did not start again on the key frame")
	}
	close(stop)
	p.deliver(h264AU{nals: n, key: true})
	if len(quick) != 6 {
		t.Errorf("a stopped pump still sent: %d", len(quick))
	}
}

// Starting over ends the viewers and connections there are, stops their pump, and a pump that
// was already stopped leaves the next one's viewers alone.
func TestH264StartOver(t *testing.T) {
	ours, theirs := net.Pipe()
	defer theirs.Close()
	ch := make(chan streamPic, 1)
	stop := make(chan struct{})
	f := &Feature{subs: map[chan streamPic]struct{}{ch: {}}, conns: map[net.Conn]struct{}{ours: {}},
		stopPic: func() { close(stop) }}
	old := make(chan struct{})
	close(old)
	f.startOver(old)
	if len(f.subs) != 1 || stopped(stop) {
		t.Fatal("a stopped pump ended the next one's viewers")
	}
	f.startOver(stop)
	if _, open := <-ch; open || len(f.subs) != 0 || !stopped(stop) || f.stopPic != nil {
		t.Error("the viewer or the pump is still there")
	}
	if _, err := ours.Write([]byte{1}); err == nil {
		t.Error("the connection is still open")
	}
	f.unsubscribe(ch) // the session's own ending, after: nothing left to do
}

// When the camera stops, viewers the black picture did not reach are let go; others stay.
func TestH264BlackOrGone(t *testing.T) {
	ch, stop := make(chan streamPic, 4), make(chan struct{})
	f := &Feature{subs: map[chan streamPic]struct{}{ch: {}}, stopPic: func() { close(stop) }}
	p := &h264Pump{f: f, stop: stop, behind: map[chan streamPic]bool{ch: true}}
	p.deliver(h264AU{nals: [][]byte{{0x65}}, key: true, at: 2 * time.Second})
	p.blackSince(1999999500 * time.Nanosecond)
	p.blackSince(2*time.Second + 300*time.Nanosecond) // the encoder keeps microseconds
	if len(f.subs) != 1 || len(ch) != 1 {
		t.Fatal("a viewer that has the black picture was let go, or did not get it")
	}
	p.blackSince(2*time.Second + time.Millisecond)
	if len(f.subs) != 0 || !stopped(stop) {
		t.Error("a viewer was left on the last view of the room")
	}
}
