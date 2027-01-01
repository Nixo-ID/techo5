//go:build dot || spot || panel

package camstream

func h264Active() bool                                                { return false }
func wantKey()                                                        {}
func subBuffer() int                                                  { return 1 }
func (f *Feature) pumpH264(frames <-chan frame, stop <-chan struct{}) { f.pump(frames, stop) }
