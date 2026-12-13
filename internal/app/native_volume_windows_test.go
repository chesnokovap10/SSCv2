package app

import (
	"sscv2/internal/config"
	"sscv2/internal/ipc"
	"testing"
)

func TestNativeCarryUsesCurrentVolume(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	a := App{s: &config.Settings{NativeA2DPAddress: "demo", NativeStereoVolume: &config.StereoVolume{Level: 0.9}}}
	p := nativeProcess{deviceAddress: "demo", volume: ipc.NativeVolume{Endpoint: "test", Level: 31, Muted: true}}
	a.mu.Lock()
	a.keepNativeVolumeLocked(&p)
	a.mu.Unlock()
	a.flushVolumeSave()
	s, err := config.Load()
	if err != nil || !s.HeadphonesMuted || !s.NativeStereoVolume.Muted || s.NativeStereoVolume.Level != float32(31)/127 {
		t.Fatal(err, s.NativeStereoVolume)
	}
}
