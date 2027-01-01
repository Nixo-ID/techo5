package venus

import (
	"os"
	"path/filepath"
	"testing"
)

// A fake sysfs as on the View: /sys/class/video4linux/video7/device → soc/core, the encoder its child
// core/core:video-encoder, the bus soc above; all with power/control "auto".
func fakeSys(t *testing.T) (enc, core string) {
	t.Helper()
	root := t.TempDir()
	core = filepath.Join(root, "devices/soc/core")
	enc = filepath.Join(core, "core:video-encoder")
	for _, d := range []string{enc, core, filepath.Dir(core)} {
		if err := os.MkdirAll(filepath.Join(d, "power"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "power/control"), []byte("auto\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "class/video4linux/video7")
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(core, filepath.Join(link, "device")); err != nil {
		t.Fatal(err)
	}
	was := sysRoot
	sysRoot = root
	t.Cleanup(func() { sysRoot = was })
	return enc, core
}

func control(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "power/control"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPMHoldNestsAndGivesBack(t *testing.T) {
	enc, core := fakeSys(t)
	r1 := pmHold("/dev/video7")
	if control(t, enc) != "on" || control(t, core) != "on" {
		t.Fatalf("held: enc %q core %q, want on", control(t, enc), control(t, core))
	}
	if bus := control(t, filepath.Dir(core)); bus != "auto\n" {
		t.Fatalf("the bus above the core was touched: %q", bus)
	}
	r2 := pmHold("/dev/video7")
	r1()
	r1() // twice is once
	if control(t, enc) != "on" {
		t.Fatal("given back while a second hold is on")
	}
	r2()
	if control(t, enc) != "auto" || control(t, core) != "auto" {
		t.Fatalf("after the last release: enc %q core %q, want auto", control(t, enc), control(t, core))
	}
}

func TestPMHoldWithoutSysfs(t *testing.T) {
	was := sysRoot
	sysRoot = t.TempDir()
	defer func() { sysRoot = was }()
	pmHold("/dev/video7")() // nothing there, nothing to do, no panic
}
