package camstream

// H.264 over RTP (RFC 6184, packetization mode 1: single NAL units and FU-A), for the hardware encoder
// (h264.go).

import (
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sync"
	"time"
)

// h264PT is the dynamic payload type the SDP gives H.264.
const h264PT = 96

// h264 is the stream: the crop of the sensor's frame (1296x980 on the View, 1296x972 on the Smart Display 8)
// and what the encoder is asked for. Venus takes widths in steps of 128 and heights in steps of 32.
var h264 = struct{ x0, y0, w, h, fps, kbps, gop int }{x0: 8, y0: 10, w: 1280, h: 960, fps: 30, kbps: 3000, gop: 60}

// streamPic is one picture ready for RTP: a JPEG (rtpjpeg.Frame) or an H.264 access unit.
type streamPic interface {
	Packets(seq *uint16, ts, ssrc uint32, mtu int) [][]byte
}

// keyed is a picture a viewer can start on, or not.
type keyed interface{ Key() bool }

// h264AU is one access unit: its NAL units, without start codes.
type h264AU struct {
	nals [][]byte
	key  bool
	at   time.Duration // its picture's time
}

func (a h264AU) Key() bool         { return a.key }
func (a h264AU) At() time.Duration { return a.at }

// timed is a picture that knows its own time on the stream's clock.
type timed interface{ At() time.Duration }

// stopped is whether a pump has been told to stop. Asked under f.mu before sending: the last viewer's
// going closes stop before the next one can come (startMu), so a pump that is not stopped is sending to
// viewers of its own.
func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func rtpHeader(b []byte, marker bool, seq uint16, ts, ssrc uint32) {
	b[0] = 0x80
	b[1] = h264PT
	if marker {
		b[1] |= 0x80
	}
	binary.BigEndian.PutUint16(b[2:], seq)
	binary.BigEndian.PutUint32(b[4:], ts)
	binary.BigEndian.PutUint32(b[8:], ssrc)
}

// Packets is the access unit as RTP packets of at most mtu bytes, the marker on its last.
func (a h264AU) Packets(seq *uint16, ts, ssrc uint32, mtu int) [][]byte {
	var out [][]byte
	room := mtu - 12
	for i, n := range a.nals {
		last := i == len(a.nals)-1
		if len(n) <= room {
			p := make([]byte, 12+len(n))
			rtpHeader(p, last, *seq, ts, ssrc)
			copy(p[12:], n)
			out = append(out, p)
			*seq++
			continue
		}
		hdr := n[0]
		body := n[1:]
		first := true
		for len(body) > 0 {
			chunk := min(len(body), room-2)
			end := chunk == len(body)
			p := make([]byte, 12+2+chunk)
			rtpHeader(p, last && end, *seq, ts, ssrc)
			p[12] = hdr&0xE0 | 28 // FU indicator: F, NRI, type 28
			p[13] = hdr & 0x1F    // FU header: the NAL's type
			if first {
				p[13] |= 0x80
			}
			if end {
				p[13] |= 0x40
			}
			copy(p[14:], body[:chunk])
			out = append(out, p)
			*seq++
			body = body[chunk:]
			first = false
		}
	}
	return out
}

// splitAnnexB is a coded buffer's NAL units, without their start codes.
func splitAnnexB(b []byte) [][]byte {
	var nals [][]byte
	start := -1
	for i := 0; i+2 < len(b); {
		if b[i] == 0 && b[i+1] == 0 && (b[i+2] == 1 || (i+3 < len(b) && b[i+2] == 0 && b[i+3] == 1)) {
			sc := 3
			if b[i+2] == 0 {
				sc = 4
			}
			if start >= 0 {
				nals = append(nals, trimZeros(b[start:i]))
			}
			i += sc
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(b) {
		nals = append(nals, trimZeros(b[start:]))
	}
	out := nals[:0]
	for _, n := range nals {
		if len(n) > 0 {
			out = append(out, n)
		}
	}
	return out
}

func trimZeros(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// paramSets is the stream's last SPS and PPS.
type paramSets struct{ sps, pps []byte }

// sdpParams is what the running encoder last sent, for the SDP.
var sdpParams struct {
	sync.Mutex
	paramSets
}

// accessUnit makes an access unit of a coded buffer. The parameter sets in it are kept in ps, and put
// before a key frame that lacks them.
func (ps *paramSets) accessUnit(b []byte, at time.Duration) h264AU {
	nals := splitAnnexB(b)
	au := h264AU{at: at}
	hasSPS, hasPPS := false, false
	for _, n := range nals {
		switch n[0] & 0x1F {
		case 5:
			au.key = true
		case 7:
			hasSPS, ps.sps = true, append([]byte(nil), n...) // a copy: n holds on to the whole picture
		case 8:
			hasPPS, ps.pps = true, append([]byte(nil), n...)
		}
	}
	if hasSPS || hasPPS {
		sdpParams.Lock()
		sdpParams.paramSets = *ps
		sdpParams.Unlock()
	}
	if au.key && (!hasSPS || !hasPPS) {
		var pre [][]byte
		if !hasSPS && ps.sps != nil {
			pre = append(pre, ps.sps)
		}
		if !hasPPS && ps.pps != nil {
			pre = append(pre, ps.pps)
		}
		nals = append(pre, nals...)
	}
	au.nals = nals
	return au
}

// h264SDP is the SDP media lines for H.264, with the parameter sets once known;
// they come in the stream anyway.
func h264SDP() string {
	s := fmt.Sprintf("m=video 0 RTP/AVP %d\r\na=rtpmap:%d H264/90000\r\na=fmtp:%d packetization-mode=1", h264PT, h264PT, h264PT)
	sdpParams.Lock()
	ps := sdpParams.paramSets
	sdpParams.Unlock()
	if len(ps.sps) >= 4 && len(ps.pps) > 0 {
		s += fmt.Sprintf(";profile-level-id=%02X%02X%02X;sprop-parameter-sets=%s,%s", ps.sps[1], ps.sps[2], ps.sps[3],
			base64.StdEncoding.EncodeToString(ps.sps), base64.StdEncoding.EncodeToString(ps.pps))
	}
	return s + "\r\na=control:track1\r\n"
}
