package camstream

import (
	"bytes"
	"testing"
	"time"
)

// Annex B split, and FU-A that puts the NAL back together.
func TestH264Packets(t *testing.T) {
	sps := []byte{0x67, 0x4d, 0x00, 0x28, 1, 2}
	pps := []byte{0x68, 0xee, 0x3c, 0x80}
	idr := append([]byte{0x65}, bytes.Repeat([]byte{7}, 5000)...)
	var b []byte
	for _, n := range [][]byte{sps, pps, idr} {
		b = append(append(b, 0, 0, 0, 1), n...)
	}
	var ps paramSets
	au := ps.accessUnit(b, time.Second)
	if !au.key || len(au.nals) != 3 {
		t.Fatalf("access unit: key %v, %d NALs", au.key, len(au.nals))
	}
	var seq uint16 = 65530
	pk := au.Packets(&seq, 1000, 42, 1400)
	if pk[len(pk)-1][1]&0x80 == 0 || pk[0][1]&0x80 != 0 {
		t.Error("marker should be on the last packet only")
	}
	var got []byte
	for _, p := range pk[2:] {
		if len(p) > 1400 || p[12]&0x1F != 28 {
			t.Fatalf("not an FU-A of at most 1400 bytes: %d", len(p))
		}
		if p[13]&0x80 != 0 {
			got = append(got, p[12]&0xE0|p[13]&0x1F)
		}
		got = append(got, p[14:]...)
	}
	if !bytes.Equal(got, idr) {
		t.Error("FU-A did not put the IDR back together")
	}
	// A key frame without its parameter sets gets the last ones.
	au2 := ps.accessUnit(append([]byte{0, 0, 1}, idr...), 0)
	if len(au2.nals) != 3 || au2.nals[0][0]&0x1F != 7 {
		t.Errorf("parameter sets not put before a bare key frame: %d NALs", len(au2.nals))
	}
	if s := h264SDP(); !bytes.Contains([]byte(s), []byte("sprop-parameter-sets=")) || !bytes.Contains([]byte(s), []byte("profile-level-id=4D0028")) {
		t.Errorf("SDP: %q", s)
	}
}
