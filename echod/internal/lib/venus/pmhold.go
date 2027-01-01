package venus

// Keep Venus out of Linux runtime suspend
// while an encoder is open. qcom-venus autosuspends the encoder and the core 2 s after the last buffer
// (pm_runtime_set_autosuspend_delay 2000 in venc.c) even with a session open; the next command then
// faults in the firmware (Err_Fatal VenusCoreCtrl_AhbVbifErrorIRQ, "recovery failed to init HFI").
// Measured on a ThinkSmart View: with power/control "auto" both went "suspended" 2 s into a mute and the
// fault followed; with "on" the same 25 s mute closed cleanly. The right fix is in the kernel (the
// encoder holding a runtime PM reference while it streams); until then echod does it from
// user space, as root, through sysfs, and gives the devices back to runtime PM when the encoder closes.

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// sysRoot is where sysfs is; a variable for tests.
var sysRoot = "/sys"

var (
	pmMu    sync.Mutex
	pmHolds int
	pmWas   map[string]string // power/control file → what it said before the first hold
)

// pmControls are the runtime PM switches for the video node dev: its device, the Venus core (on the View
// /dev/video7's device is soc@0/1d00000.venus), and the core's encoder child (1d00000.venus:video-encoder),
// which suspends on its own.
func pmControls(dev string) []string {
	d, err := filepath.EvalSymlinks(filepath.Join(sysRoot, "class/video4linux", filepath.Base(dev), "device"))
	if err != nil {
		return nil
	}
	kids, _ := filepath.Glob(filepath.Join(d, "*video-encoder*"))
	var out []string
	for _, p := range append([]string{d}, kids...) {
		f := filepath.Join(p, "power/control")
		if _, err := os.Stat(f); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// pmHold keeps the encoder for dev and the core out of runtime suspend until release, which hands them back
// to what they were when the first hold began. Holds nest; a sysfs that is not there is nothing to hold.
func pmHold(dev string) (release func()) {
	pmMu.Lock()
	defer pmMu.Unlock()
	if pmHolds == 0 {
		pmWas = map[string]string{}
		for _, f := range pmControls(dev) {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			was := strings.TrimSpace(string(b))
			if err := os.WriteFile(f, []byte("on"), 0); err != nil {
				slog.Warn("venus: runtime suspend not held off", "control", f, "err", err)
				continue
			}
			pmWas[f] = was
		}
	}
	pmHolds++
	var once sync.Once
	return func() {
		once.Do(func() {
			pmMu.Lock()
			defer pmMu.Unlock()
			if pmHolds--; pmHolds > 0 {
				return
			}
			for f, was := range pmWas {
				if err := os.WriteFile(f, []byte(was), 0); err != nil {
					slog.Warn("venus: runtime suspend not given back", "control", f, "err", err)
				}
			}
			pmWas = nil
		})
	}
}
