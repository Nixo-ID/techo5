//go:build !(linux && arm)

package venus

import "time"

// Encoder is not there on this build.
type Encoder struct{}

func Open(string, Config) (*Encoder, error)                         { return nil, ErrNotHere }
func (*Encoder) Frame() (*Picture, error)                           { return nil, ErrNotHere }
func (*Encoder) Coded(time.Duration) ([]byte, time.Duration, error) { return nil, 0, ErrNotHere }
func (*Encoder) ForceKey()                                          {}
func (*Encoder) Close() error                                       { return nil }
