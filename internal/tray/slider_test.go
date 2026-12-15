package tray

import (
	"testing"
	"time"
)

func TestSliderWheel(t *testing.T) {
	s := &menuSlider{menu: 1, level: 64, available: true}
	level := s.level
	tr := &Tray{
		volumeRow: s,
		Volume:    func() (uint8, bool, bool) { return level, false, true },
		SetVolume: func(v uint8) { level = v },
	}
	scroll := func(delta int, want uint8) {
		t.Helper()
		tr.sliderMessage(sliderWheelMsg, uintptr(uint16(delta))<<16|1, s.menu)
		if level != want || s.level != want {
			t.Fatalf("delta %d: volume %d, displayed %d, want %d", delta, level, s.level, want)
		}
	}
	scroll(120, 64) // closed menu
	tr.openMenu = &liveMenu{handle: s.menu}
	scroll(120, 68) // no hover or selection
	tr.activeMenus = []uintptr{s.menu, 2}
	scroll(-240, 60)
	scroll(-10, 60)
	scroll(-10, 60)
	scroll(-10, 61)
	scroll(120, 57)
	scroll(-120, 61)
	scroll(15, 61)
	scroll(15, 60)
	s.lastSmoothScroll = time.Now().Add(-time.Second)
	scroll(2400, 127)
	scroll(-20, 127)
	scroll(30, 126)
	s.lastSmoothScroll = time.Now().Add(-time.Second)
	scroll(-4800, 0)
	scroll(20, 0)
	scroll(-30, 1)
	s.dragging = true
	scroll(120, 1)
	s.dragging, s.mutePressed = false, true
	scroll(120, 1)
	s.mutePressed, s.available = false, false
	scroll(120, 1)
}
