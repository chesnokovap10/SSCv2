package nativebt

import (
	"context"
	"io"
	"net"
	"sscv2/internal/audio"
	"testing"
	"time"
)

func TestStaleRenderCannotPlayAfterIdle(t *testing.T) {
	data := make([]byte, 8192)
	for j := 1; j < len(data); j += 2 {
		data[j] = 64
	}
	var source pcmSource
	source.store(data, time.Now())
	r := renderPCM{read: source.read, trimSource: source.trim}
	p := make([]float32, 2048)
	if err := r.fill(context.Background(), p); err != nil || p[1024] == 0 || r.queued != 4096 {
		t.Fatal(err, r.queued)
	}
	r.lastFill = time.Now().Add(-time.Second)
	source.latest = r.lastFill
	if err := r.fill(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	for i, x := range p {
		if x != 0 {
			t.Fatal("replayed stale PCM", i, x)
		}
	}
}

func TestRejectedUnmuteRetriesBounded(t *testing.T) {
	link, sink := net.Pipe()
	defer link.Close()
	defer sink.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newBudsVolume()
	v.set(0)
	go func() { _ = serveAVRCP(ctx, link, io.Discard, make(chan int, 1), v, &audio.Activity{}) }()
	frame := make([]byte, 14)
	sink.SetDeadline(time.Now().Add(3 * time.Second))
	for i := range 4 {
		if _, err := io.ReadFull(sink, frame); err != nil {
			t.Fatal(err)
		}
		if i != 0 && frame[13] != 95 {
			t.Fatal("stale target", frame[13])
		}
		frame[0] |= 2
		frame[3] = 9
		if i > 0 {
			frame[3] = 10
			frame[13] = 0
		}
		if _, err := sink.Write(frame); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			v.set(95)
		}
	}
	sink.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if n, err := sink.Read(frame); err == nil || n != 0 {
		t.Fatal("unbounded retry")
	}
}
