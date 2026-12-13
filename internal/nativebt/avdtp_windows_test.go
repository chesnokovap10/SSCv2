package nativebt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"sscv2/internal/config"
	"sscv2/internal/ipc"
)

type avdtpTestLink struct {
	replies [][]byte
	writes  [][]byte
}

func (l *avdtpTestLink) Read(p []byte) (int, error) {
	if len(l.replies) == 0 {
		return 0, io.EOF
	}
	n := copy(p, l.replies[0])
	l.replies = l.replies[1:]
	return n, nil
}

func (l *avdtpTestLink) Write(p []byte) (int, error) {
	l.writes = append(l.writes, bytes.Clone(p))
	return len(p), nil
}

func TestNativeUHQConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rate       byte
		force      bool
		configured bool
	}{
		{"advertised", 0x3e, false, true},
		{"unadvertised", 0x3c, false, false},
		{"forced", 0x3c, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := &avdtpTestLink{replies: [][]byte{
				{0x02, discover, 4, 8},
				{0x12, getAllCapabilities, 7, 9, 0, 0xff, 0x75, 0, 0, 0, 3, 1, tc.rate},
				{0x23, setConfiguration, 7, 0x29},
			}}
			stream := ipc.NativeStream{Mode: config.ModeSSCUHQ, BitrateKbps: 152, TryUHQ: tc.force}
			var reported bool
			err := inspect(context.Background(), link, io.Discard, func() (io.WriteCloser, error) {
				t.Fatal("rejected configuration opened a media channel")
				return nil, nil
			}, nil, stream, func(caps ipc.CodecCapabilities) { reported = caps.SSCUHQ })
			if err == nil || reported != (tc.rate&2 != 0) {
				t.Fatalf("discovery reported %t, negotiation error: %v", reported, err)
			}
			if got := len(link.writes) == 3; got != tc.configured {
				t.Fatalf("configuration sent = %t, want %t", got, tc.configured)
			}
			if tc.configured {
				packet := link.writes[2]
				if packet[1] != setConfiguration || packet[len(packet)-1] != 0x0a {
					t.Fatalf("expected 96 kHz SetConfiguration, got %x", packet)
				}
			}
		})
	}
}

func TestNativeAACAutoUsesSinkLimit(t *testing.T) {
	codec := []byte{0, 2, 0x80, 0, 0x84, 0x02, 0xee, 0x00} // 192 kbps
	link := &avdtpTestLink{replies: [][]byte{
		{0x02, discover, 4, 8},
		append([]byte{0x12, getAllCapabilities, 7, 8}, codec...),
		{0x22, setConfiguration},
		{0x32, openStream},
		{0x42, startStream},
		{0x52, suspendStream},
		{0x62, abort},
	}}
	media := &testMedia{}
	var rate int
	err := inspect(context.Background(), link, io.Discard, func() (io.WriteCloser, error) {
		return media, nil
	}, func(_ io.Writer, kbps int) error {
		rate = kbps
		return nil
	}, ipc.NativeStream{Mode: config.ModeAAC, BitrateKbps: 224, AutoAAC: true}, nil)
	if err != nil || rate != 192 {
		t.Fatalf("negotiated %d kbps, error %v", rate, err)
	}
	configuration := link.writes[2]
	if got := configuration[len(configuration)-3:]; !bytes.Equal(got, codec[5:]) {
		t.Fatalf("configured bitrate bytes = %x, want %x", got, codec[5:])
	}
	if got := codecConfiguration(config.ModeAAC, codec, 224); got != nil {
		t.Fatalf("explicit 224 kbps unexpectedly accepted: %x", got)
	}
}

type testMedia struct{ bytes.Buffer }

func (*testMedia) Close() error { return nil }

func TestAVDTPReadHonorsCancellation(t *testing.T) {
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := avdtpSession{link: local, ctx: ctx}
	done := make(chan error, 1)
	go func() {
		_, err := session.command(discover)
		done <- err
	}()
	_ = remote.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(remote, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected deadline error, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AVDTP read did not stop")
	}
}

func TestCancellationUnblocksMediaWrite(t *testing.T) {
	local, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	m := newAVDTPMedia(ctx, local)
	defer m.Close()
	done := make(chan error, 1)
	go func() { _, err := m.Write([]byte{1, 2}); done <- err }()
	var first [1]byte
	if _, err := peer.Read(first[:]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write completed after cancellation")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("media write blocked")
	}
}

func TestDiscoveryCacheBelongsToSignalingSession(t *testing.T) {
	link := &avdtpTestLink{replies: [][]byte{{0x02, discover, 4, 8}, {0x12, getAllCapabilities, 7, 8, 0, 2, 0x80, 0, 0x84, 0, 0, 0}}}
	p := avdtpSession{ctx: context.Background(), link: link}
	for range 2 {
		var caps ipc.CodecCapabilities
		if err := p.inspect(io.Discard, nil, nil, ipc.NativeStream{}, func(c ipc.CodecCapabilities) { caps = c }); err != nil || !caps.AAC {
			t.Fatal(caps, err)
		}
	}
	if len(link.writes) != 2 {
		t.Fatal("repeated discovery")
	}
	p.close()
	if p.caps != nil || p.endpoints != nil {
		t.Fatal("cache survived connection loss")
	}
}

func TestDelayReportingDuringSetupAndStream(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		link := &avdtpTestLink{replies: [][]byte{
			{0x02, discover, 4, 8},
			{0x12, getAllCapabilities, 7, 8, 0, 2, 0x80, 0, 0x84, 0x02, 0xee, 0x00, 8, 0},
		}}
		if fallback {
			link.replies = append(link.replies, []byte{0x23, setConfiguration, 8, 0x29}, []byte{0x32, setConfiguration}, []byte{0x43, openStream, 0x12}, []byte{0x52, abort})
		} else {
			link.replies = append(link.replies, []byte{0x22, setConfiguration}, []byte{0xc0, delayReport, 4, 9, 0x60}, []byte{0x33, openStream, 0x12}, []byte{0x42, abort})
		}
		var delay uint16
		p := avdtpSession{ctx: context.Background(), link: link, onDelay: func(v uint16) { delay = v }}
		err := p.inspect(io.Discard, func() (io.WriteCloser, error) { t.Fatal("unexpected media"); return nil, nil }, nil, ipc.NativeStream{Mode: config.ModeAAC, BitrateKbps: 192}, nil)
		if err == nil || len(link.replies) != 0 || !bytes.HasSuffix(link.writes[2], []byte{8, 0}) {
			t.Fatal(err, link.writes)
		}
		if fallback {
			if delay != 0 || p.delayEnabled || !bytes.Equal(link.writes[2][1:len(link.writes[2])-2], link.writes[3][1:]) {
				t.Fatal(link.writes)
			}
			continue
		}
		if delay != 2400 || !bytes.Equal(link.writes[4], []byte{0xc2, delayReport}) {
			t.Fatal(delay, link.writes)
		}
		for _, pkt := range [][]byte{{0xa0, delayReport, 4, 0, 9}, {0xb0, delayReport, 8, 2, 2}, {0xc0, delayReport, 4}} {
			if err := p.streamingCommand(nil, pkt); err != nil {
				t.Fatal(err)
			}
		}
		if delay != 9 || link.writes[len(link.writes)-1][0] != 0xc3 {
			t.Fatal(delay, link.writes)
		}
	}
}
