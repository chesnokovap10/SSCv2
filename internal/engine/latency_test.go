package engine

import (
	"slices"
	"testing"
	"time"
)

type captureProbe struct {
	Encoder
	blocks [][]float32
}

func (*captureProbe) FrameLen() int { return 1024 }
func (e *captureProbe) Encode(p []float32) ([]byte, error) {
	e.blocks = append(e.blocks, slices.Clone(p))
	return nil, nil
}

func TestQPCJumpRebasesResidual(t *testing.T) {
	var p pipeline
	e := new(captureProbe)
	p.set(e, 1005, false)
	p.setVolume(127, false)
	now := time.Now()
	for i := range 35 {
		at := now.Add(time.Duration(i) * 10 * time.Millisecond)
		if i == 0 {
			at = at.Add(-time.Second)
		}
		p.onCapture(make([]float32, 960), 480, 2, 48000, false, nil, at, p.generation.Load())
		if at.Sub(p.pcmAt) > 30*time.Millisecond {
			t.Fatalf("stale PCM clock after block %d: %s", i, at.Sub(p.pcmAt))
		}
	}
	if len(e.blocks) != 15 {
		t.Fatal(len(e.blocks))
	}
}

func TestMuteCannotLeakAcrossPartialCodecFrames(t *testing.T) {
	var p pipeline
	e := new(captureProbe)
	p.set(e, 1005, false)
	s := make([]float32, 960)
	for i := range s {
		s[i] = 1
	}
	for i := range 6 {
		p.setVolume(127, i == 2)
		p.onCapture(s, 480, 2, 48000, false, nil, time.Now(), p.generation.Load())
	}
	for i, v := range append(e.blocks[0], e.blocks[1]...) {
		if (v == 0) != (i >= 1920 && i < 2880) {
			t.Fatalf("frame %d channel %d: %f", i/2, i%2, v)
		}
	}
}
