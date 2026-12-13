package nativebt

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"sscv2/internal/bitrate"
	"sscv2/internal/config"
	"sscv2/internal/driver"
	"sscv2/internal/ipc"
)

const (
	discover           = 0x01
	setConfiguration   = 0x03
	abort              = 0x0a
	openStream         = 0x06
	startStream        = 0x07
	suspendStream      = 0x09
	getAllCapabilities = 0x0c
	delayReport        = 0x0d
	delayCategory      = 8
	getCapabilities    = 0x02
)

// The transport presents one L2CAP SDU per read or write.
type avdtpSession struct {
	onDelay      func(uint16)
	delayEnabled bool
	endpoints    []byte
	caps         map[byte][]byte
	released     bool
	link         io.ReadWriter
	label        byte
	ctx          context.Context
}

type rejection struct {
	messageType byte
	payload     []byte
}

func (r *rejection) Error() string {
	return fmt.Sprintf("AVDTP rejected command (type %d, payload % x)", r.messageType, r.payload)
}

func (p *avdtpSession) command(signal byte, payload ...byte) ([]byte, error) {
	ctx := p.ctx
	timeout := 2 * time.Second
	if signal == abort {
		// Give Abort its own bounded window after cancellation of the stream.
		ctx, timeout = context.Background(), 500*time.Millisecond
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if link, ok := p.link.(interface{ SetDeadline(time.Time) error }); ok {
		if err := link.SetDeadline(time.Now().Add(timeout)); err != nil {
			return nil, err
		}
		fired := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = link.SetDeadline(time.Now())
			close(fired)
		})
		defer func() {
			if !stop() {
				<-fired
			}
		}()
	}
	label := p.label
	p.label = (label + 1) & 15
	packet := append([]byte{label << 4, signal}, payload...)
	n, err := p.link.Write(packet)
	if err != nil {
		return nil, err
	}
	if n != len(packet) {
		return nil, io.ErrShortWrite
	}

	reply := make([]byte, 65535)
	var fragments []byte
	var remaining byte
	var responseKind byte
	for {
		n, err = p.link.Read(reply)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrUnexpectedEOF
		}
		header := reply[0]
		packetType, kind := header>>2&3, header&3
		if kind == 0 {
			if packetType == 0 && n >= 2 && reply[1]&0x3f == delayReport {
				if err := p.streamingCommand(nil, reply[:n]); err != nil {
					return nil, err
				}
				continue
			}
			// We initiate signaling and have no endpoints to offer to the peer.
			if packetType <= 1 {
				signalIndex := 1 + int(packetType)
				if n <= signalIndex {
					return nil, fmt.Errorf("truncated incoming AVDTP command: % x", reply[:n])
				}
				reject := []byte{header&0xf0 | 1, reply[signalIndex] & 0x3f}
				written, err := p.link.Write(reject)
				if err != nil {
					return nil, err
				}
				if written != len(reject) {
					return nil, io.ErrShortWrite
				}
			}
			continue
		}
		if header>>4 != label {
			return nil, fmt.Errorf("unexpected AVDTP transaction: % x", reply[:n])
		}
		switch packetType {
		case 0:
			if remaining != 0 || n < 2 || reply[1] != signal {
				return nil, fmt.Errorf("unexpected AVDTP signal: % x", reply[:n])
			}
			return avdtpResponse(kind, reply[2:n])
		case 1:
			if remaining != 0 || n < 3 || reply[1] < 2 || reply[2] != signal {
				return nil, fmt.Errorf("invalid AVDTP start fragment: % x", reply[:n])
			}
			remaining, responseKind = reply[1]-1, kind
			fragments = append(fragments, reply[3:n]...)
		default:
			if remaining == 0 || kind != responseKind || (packetType == 3) != (remaining == 1) ||
				len(fragments)+n-1 > len(reply) {
				return nil, fmt.Errorf("invalid AVDTP continuation: % x", reply[:n])
			}
			fragments = append(fragments, reply[1:n]...)
			remaining--
			if remaining == 0 {
				return avdtpResponse(kind, fragments)
			}
		}
	}
}

func avdtpResponse(kind byte, payload []byte) ([]byte, error) {
	if kind == 2 {
		return payload, nil
	}
	return nil, &rejection{kind, payload}
}

func inspect(ctx context.Context, link io.ReadWriter, out io.Writer, openMedia func() (io.WriteCloser, error), send func(io.Writer, int) error, stream ipc.NativeStream, capabilities func(ipc.CodecCapabilities)) error {
	p := avdtpSession{link: link, ctx: ctx}
	return p.inspect(out, openMedia, send, stream, capabilities)
}

func (p *avdtpSession) inspect(out io.Writer, openMedia func() (io.WriteCloser, error), send func(io.Writer, int) error, stream ipc.NativeStream, capabilities func(ipc.CodecCapabilities)) error {
	endpoints := p.endpoints
	var err error
	if endpoints == nil {
		endpoints, err = p.command(discover)
	}
	if err != nil {
		return fmt.Errorf("discover: %w", err)
	}
	if len(endpoints)%2 != 0 {
		return fmt.Errorf("invalid endpoint list: % x", endpoints)
	}
	var supportsDelay [64]bool
	var selectedSEID byte
	var selectedCodec []byte
	selectedRate := stream.BitrateKbps
	var experimentalSEID byte
	var experimentalCodec []byte
	var advertised ipc.CodecCapabilities
	var rejected error
	for i := 0; i < len(endpoints); i += 2 {
		seid := endpoints[i] >> 2
		if endpoints[i+1]>>3 != 1 {
			continue // Audio sink only.
		}
		fmt.Fprintf(out, "SEID %d (in use: %t)\n", seid, endpoints[i]&2 != 0)
		caps, cached := p.caps[seid]
		if !cached {
			caps, err = p.command(getAllCapabilities, seid<<2)
			if reject, ok := err.(*rejection); ok &&
				(reject.messageType == 1 || len(reject.payload) == 1 && reject.payload[0] == 0x19) {
				caps, err = p.command(getCapabilities, seid<<2)
			}
			if err == nil {
				if p.caps == nil {
					p.caps = make(map[byte][]byte)
				}
				p.caps[seid] = caps
			}
		} else {
			err = nil
		}
		if err != nil {
			err = fmt.Errorf("SEID %d capabilities: %w", seid, err)
			var reject *rejection
			if !errors.As(err, &reject) || openMedia == nil {
				return err
			}
			rejected = errors.Join(rejected, err)
			fmt.Fprintln(out, err)
			continue
		}
		for len(caps) > 0 {
			if len(caps) < 2 || int(caps[1]) > len(caps)-2 {
				return fmt.Errorf("SEID %d: truncated capabilities: % x", seid, caps)
			}
			size := int(caps[1])
			value := caps[2 : 2+size]
			if caps[0] == delayCategory && size == 0 {
				supportsDelay[seid] = true
			}
			if caps[0] == 7 {
				if len(value) < 2 {
					return fmt.Errorf("SEID %d: truncated media codec", seid)
				}
				fmt.Fprintf(out, "  media type %#x, codec %#02x, data % x\n", value[0]>>4, value[1], value[2:])
				advertised.SSC = advertised.SSC || sscSupportsRate(value, 0x04)
				advertised.SSCUHQ = advertised.SSCUHQ || sscSupportsRate(value, 0x02)
				if supportsAAC(value, 0) {
					limit := uint32(aacMaxBitrate(value))
					if limit == 0 {
						advertised.AACMaxBps = 0
					} else if !advertised.AAC || advertised.AACMaxBps != 0 {
						advertised.AACMaxBps = max(advertised.AACMaxBps, limit)
					}
					advertised.AAC = true
				}
				if endpoints[i]&2 == 0 && openMedia != nil && (selectedSEID == 0 || stream.AutoAAC && selectedRate < stream.BitrateKbps) {
					rate := stream.BitrateKbps
					if stream.Mode == config.ModeAAC && stream.AutoAAC {
						rate = autoAACRate(value, rate)
					}
					codec := codecConfiguration(stream.Mode, value, rate)
					if codec != nil && (selectedSEID == 0 || rate > selectedRate) {
						selectedSEID, selectedCodec, selectedRate = seid, codec, rate
					} else if codec == nil && experimentalSEID == 0 && stream.Mode == config.ModeSSCUHQ && stream.TryUHQ && sscSupportsRate(value, 0x04) {
						experimentalSEID = seid
						experimentalCodec = sscConfiguration(value, 0x02)
					}
				}
			}
			caps = caps[2+size:]
		}
		if selectedSEID != 0 && selectedRate == stream.BitrateKbps && capabilities == nil {
			break
		}
	}
	if rejected == nil {
		p.endpoints = endpoints
	}
	if capabilities != nil {
		advertised.Partial = rejected != nil
		capabilities(advertised)
	}
	if openMedia == nil {
		return nil
	}
	if selectedSEID == 0 {
		selectedSEID, selectedCodec = experimentalSEID, experimentalCodec
		if selectedSEID == 0 {
			return errors.Join(fmt.Errorf("no idle %s sink supports the requested configuration", stream.Mode), rejected)
		}
		fmt.Fprintf(out, "trying SSC UHQ on SEID %d without advertised support\n", selectedSEID)
	}
	p.delayEnabled = p.onDelay != nil && supportsDelay[selectedSEID]
	return p.stream(out, selectedSEID, selectedCodec, openMedia, func(media io.Writer) error { return send(media, selectedRate) }, stream.Mode)
}

func autoAACRate(codec []byte, ceiling int) int {
	if !supportsAAC(codec, 0) {
		return 0
	}
	rate := min(ceiling, bitrate.MaxNativeAACKbps)
	if limit := aacMaxBitrate(codec); limit > 0 {
		rate = min(rate, limit/1000)
	}
	return rate
}

func supportsAAC(codec []byte, bitrate int) bool {
	if len(codec) != 8 || codec[0]>>4 != 0 || codec[1] != 2 ||
		codec[2]&0x80 == 0 || codec[4]&0x84 != 0x84 {
		return false
	}
	maxBitrate := aacMaxBitrate(codec)
	return maxBitrate == 0 || maxBitrate >= bitrate
}

func aacMaxBitrate(codec []byte) int {
	return int(codec[5]&0x7f)<<16 | int(codec[6])<<8 | int(codec[7])
}

func sscSupportsRate(codec []byte, flag byte) bool {
	return len(codec) == 9 && codec[0]>>4 == 0 && codec[1] == 0xff &&
		binary.LittleEndian.Uint32(codec[2:6]) == 0x75 &&
		binary.LittleEndian.Uint16(codec[6:8]) == 0x0103 && codec[8]&flag != 0
}

func sscConfiguration(codec []byte, flag byte) []byte {
	return []byte{0, 0xff, 0x75, 0, 0, 0, 0x03, 0x01, flag | codec[8]&0x08}
}

func codecConfiguration(mode config.Mode, codec []byte, kbps int) []byte {
	if mode == config.ModeSSC || mode == config.ModeSSCUHQ {
		rateFlag := byte(0x04)
		if mode == config.ModeSSCUHQ {
			rateFlag = 0x02
		}
		if !sscSupportsRate(codec, rateFlag) {
			return nil
		}
		return sscConfiguration(codec, rateFlag)
	}
	bitrate := uint32(kbps * 1000)
	if kbps <= 0 || !supportsAAC(codec, int(bitrate)) {
		return nil
	}
	return []byte{0, 2, 0x80, 0, 0x84, byte(bitrate >> 16), byte(bitrate >> 8), byte(bitrate)}
}

func (p *avdtpSession) stream(out io.Writer, seid byte, codec []byte, openMedia func() (io.WriteCloser, error), send func(io.Writer) error, mode config.Mode) (result error) {
	const localSEID = 1
	payload := append([]byte{seid << 2, localSEID << 2, 1, 0, 7, byte(len(codec))}, codec...)
	base := payload
	if p.delayEnabled {
		payload = append(payload, delayCategory, 0)
	}
	_, err := p.command(setConfiguration, payload...)
	var reject *rejection
	if p.delayEnabled && errors.As(err, &reject) && (len(reject.payload) < 2 || reject.payload[0] == delayCategory) {
		p.delayEnabled = false
		_, err = p.command(setConfiguration, base...)
	}
	if err != nil {
		return fmt.Errorf("configure %s on SEID %d: %w", mode, seid, err)
	}
	defer func() {
		if _, err := p.command(abort, seid<<2); err != nil {
			result = errors.Join(result, fmt.Errorf("release %s SEID %d: %w", mode, seid, err))
		} else {
			p.released = true
		}
	}()
	if _, err := p.command(openStream, seid<<2); err != nil {
		return fmt.Errorf("open %s stream: %w", mode, err)
	}
	media, err := openMedia()
	if err != nil {
		return fmt.Errorf("open media L2CAP channel: %w", err)
	}
	defer media.Close()
	if _, err := p.command(startStream, seid<<2); err != nil {
		return fmt.Errorf("start %s stream: %w", mode, err)
	}
	controlled := newSignaledMedia(p.ctx, media)
	stopSignals := p.watchStreamingCommands(controlled)
	err = send(controlled)
	stopSignals() // only command() may read signaling after this join
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil // The deferred Abort releases the streaming endpoint.
		}
		return err
	}
	if _, err := p.command(suspendStream, seid<<2); err != nil {
		return fmt.Errorf("suspend %s stream: %w", mode, err)
	}
	fmt.Fprintf(out, "%s media channel opened, started and suspended on SEID %d\n", mode, seid)
	return nil
}

// runAVDTP opens the signaling channel and discovers the remote endpoints.
// If send is provided, it negotiates a media stream and hands it to the sender.
func runAVDTP(ctx context.Context, path string, out io.Writer, retry bool, stream ipc.NativeStream, send func(io.Writer, int) error, capabilities func(ipc.CodecCapabilities)) error {
	var p avdtpSession
	defer p.close()
	return p.run(ctx, path, out, retry, stream, send, capabilities)
}

func (p *avdtpSession) close() {
	if c, ok := p.link.(io.Closer); ok {
		_ = c.Close()
	}
	*p = avdtpSession{onDelay: p.onDelay}
}

func (p *avdtpSession) run(ctx context.Context, path string, out io.Writer, retry bool, stream ipc.NativeStream, send func(io.Writer, int) error, capabilities func(ipc.CodecCapabilities)) error {
	reused := p.link != nil
	if !reused {
		started := time.Now()
		link, err := openChannel(ctx, path, retry)
		if err != nil {
			return err
		}
		p.link = link
		fmt.Fprintf(out, "AVDTP signaling opened in %v\n", time.Since(started).Round(time.Millisecond))
	}
	p.ctx, p.released = ctx, false
	var openMedia func() (io.WriteCloser, error)
	if send != nil {
		openMedia = func() (io.WriteCloser, error) {
			media, err := openChannel(ctx, path, retry)
			if err != nil {
				return nil, err
			}
			return newAVDTPMedia(ctx, media), nil
		}
	}
	sent := false
	originalSend := send
	if send != nil {
		send = func(w io.Writer, k int) error { sent = true; return originalSend(w, k) }
	}
	err := p.inspect(out, openMedia, send, stream, capabilities)
	if err != nil || !p.released {
		p.close()
	}
	if err != nil && reused && !sent && ctx.Err() == nil {
		return p.run(ctx, path, out, retry, stream, originalSend, capabilities)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

type avdtpMedia struct {
	io.WriteCloser
	ctx      context.Context
	stop     func() bool
	deadline func(time.Time) error
}

func newAVDTPMedia(ctx context.Context, ch interface {
	io.WriteCloser
	SetWriteDeadline(time.Time) error
}) *avdtpMedia {
	m := &avdtpMedia{WriteCloser: ch, ctx: ctx, deadline: ch.SetWriteDeadline}
	m.stop = context.AfterFunc(ctx, func() { _ = ch.Close() })
	return m
}
func (m *avdtpMedia) Close() error {
	m.stop()
	return m.WriteCloser.Close()
}

func (m *avdtpMedia) Write(packet []byte) (int, error) {
	if err := m.ctx.Err(); err != nil {
		return 0, err
	}
	if err := m.deadline(time.Now().Add(time.Second)); err != nil {
		return 0, err
	}
	return m.WriteCloser.Write(packet)
}

func requireTestSigning() error {
	testSigning, err := driver.TestSigning()
	if err != nil {
		return err
	}
	if !testSigning {
		return fmt.Errorf("test-signing mode must be enabled in Windows")
	}
	return nil
}

func openChannel(ctx context.Context, path string, retry bool) (*os.File, error) {
	// The profile driver times out each L2CAP open independently.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		link, err := os.OpenFile(path, os.O_RDWR|windows.O_FILE_FLAG_OVERLAPPED, 0)
		if ctxErr := ctx.Err(); ctxErr != nil {
			if link != nil {
				_ = link.Close()
			}
			return nil, ctxErr
		}
		if !retry || !errors.Is(err, windows.ERROR_REQ_NOT_ACCEP) || time.Now().After(deadline) {
			return link, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
