package nativebt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sscv2/internal/audio"
	"sscv2/internal/bt"
	"sscv2/internal/buds"
	"sscv2/internal/driver"
	"sscv2/internal/helper"
	"sscv2/internal/ipc"
	"sscv2/internal/realtime"
)

// RunWorker keeps the process alive across codec changes. Each change releases
// the old AVDTP stream before negotiating the next one.
func RunWorker(input io.Reader, output io.Writer, handleMediaKey func(int), pauseOnLinkLoss func(bool, func(string, ...any))) int {
	reader, events := ipc.NewReader(input), ipc.NewWriter(output)
	var cfg ipc.NativeConfig
	err := reader.Read(&cfg)
	if err == nil {
		if cfg.Path == "" || cfg.RenderEndpoint == "" || cfg.Device == "" || !cfg.Stream.Valid() {
			err = errors.New("invalid native worker configuration")
		} else {
			err = runWorker(cfg, reader, events, handleMediaKey, pauseOnLinkLoss)
		}
	} else {
		err = fmt.Errorf("read native worker configuration: %w", err)
	}
	if err != nil {
		_ = events.Write(ipc.Event{Ev: ipc.EventNativeError, Msg: err.Error()})
		return 1
	}
	return 0
}

type workerLog struct{ events *ipc.Writer }

func (w workerLog) Write(p []byte) (int, error) {
	err := w.events.Write(ipc.Event{Ev: ipc.EventNativeLog, Msg: strings.TrimRight(string(p), "\r\n")})
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func runWorker(cfg ipc.NativeConfig, reader *ipc.Reader, events *ipc.Writer, handleMediaKey func(int), pauseOnLinkLoss func(bool, func(string, ...any))) error {
	out := workerLog{events: events}
	volume := newBudsVolume()
	readGain, stopVolume, err := audio.WatchEndpointPCMGain(cfg.RenderEndpoint, driver.BudsRenderName, volume.set,
		func(endpoint string, level float32, muted bool) {
			_ = events.Write(ipc.Event{Ev: ipc.EventNativeVolume, NativeVolume: &ipc.NativeVolume{
				Endpoint: endpoint, Level: audio.ScalarTo127(level), Muted: muted,
			}})
		})
	if err != nil {
		return err
	}
	defer stopVolume()
	controlCtx, stopControl := context.WithCancel(context.Background())
	defer stopControl()
	activity := &audio.Activity{}
	var lastPause atomic.Int64
	var playingStream atomic.Bool
	var budsOnce sync.Once
	equalizers := make(chan uint8, 1)
	noiseModes := make(chan uint8, 1)
	address, _ := strconv.ParseUint(strings.ReplaceAll(cfg.Device, ":", ""), 16, 48)
	go watchAVRCP(controlCtx, cfg.Path, out, func(key int) {
		if key == bt.MediaPause {
			lastPause.Store(time.Now().UnixMilli())
		}
		handleMediaKey(key)
	}, volume, activity)
	commands := make(chan ipc.NativeStream, 1)
	stop := make(chan struct{})
	defer close(stop)
	var readErr error
	go func() {
		defer close(commands)
		for {
			var command ipc.Command
			if err := reader.Read(&command); err != nil {
				if !errors.Is(err, io.EOF) {
					readErr = err
				}
				return
			}
			if command.Cmd == ipc.CommandStop {
				return
			}
			if command.Cmd == ipc.CommandEqualizer {
				if address != 0 && command.Equalizer != nil && *command.Equalizer < buds.EqualizerCount {
					select {
					case <-equalizers:
					default:
					}
					equalizers <- *command.Equalizer
				}
				continue
			}
			if command.Cmd == ipc.CommandNoiseControl {
				if address != 0 && command.NoiseMode != nil && *command.NoiseMode <= buds.NoiseAdaptive {
					select {
					case <-noiseModes:
					default:
					}
					noiseModes <- *command.NoiseMode
				}
				continue
			}
			if command.Cmd != ipc.CommandCodec || command.Native == nil || !command.Native.Valid() {
				readErr = fmt.Errorf("invalid native worker command %q", command.Cmd)
				return
			}
			select {
			case <-commands:
			default:
			}
			select {
			case commands <- *command.Native:
			case <-stop:
				return
			}
		}
	}()
	stream := cfg.Stream
	started := time.Now()
	released := make(chan error, 1)
	go func(completed chan<- error) {
		_, err := helper.Call(ipc.Request{Op: "native-a2dp-release", Device: cfg.Device})
		completed <- err
		close(completed)
	}(released)
	defer func(completed <-chan error) { <-completed }(released)
releaseWait:
	for {
		select {
		case next, open := <-commands:
			if !open {
				return readErr
			}
			stream = next
			continue releaseWait
		case err := <-released:
			if err != nil {
				return err
			}
			released = nil
		default:
			if cfg.StereoEndpoint == "" || slices.ContainsFunc(audio.List(false, audio.StateActive), func(e audio.Endpoint) bool { return e.ID == cfg.StereoEndpoint }) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
		}
		break
	}
	fmt.Fprintf(out, "A2DP endpoint released in %v\n", time.Since(started).Round(time.Millisecond))
	linkLost := func(playing bool) {
		_ = events.Write(ipc.Event{Ev: ipc.EventNativeLinkLost})
		if time.Since(time.UnixMilli(lastPause.Load())) < 2*time.Second {
			return // The headset already requested pause before the link dropped.
		}
		pauseOnLinkLoss(playing, func(format string, args ...any) { fmt.Fprintf(out, format, args...) })
	}
	capabilities := func(caps ipc.CodecCapabilities) {
		_ = events.Write(ipc.Event{Ev: ipc.EventNativeCaps, Status: &ipc.EngineStatus{SSCUHQSupported: &caps.SSCUHQ, Capabilities: &caps}})
	}

	var pcm io.ReadCloser
	defer func() {
		if pcm != nil {
			pcm.Close()
		}
	}()
	readPCM := func(ctx context.Context, buffer []byte) (int, error) {
		if pcm == nil {
			opened, err := helper.OpenBudsPCM()
			if err != nil {
				return 0, err
			}
			pcm = opened
		}
		n, err := pcm.Read(buffer)
		if err == nil || ctx.Err() != nil {
			return n, err
		}
		pcm.Close()
		pcm = nil
		// A peer may suspend media longer than the helper idle timeout.
		opened, err := helper.OpenBudsPCM()
		if err != nil {
			return 0, err
		}
		pcm = opened
		return pcm.Read(buffer)
	}
	var source pcmSource
	var startPCM sync.Once
	var pumping sync.WaitGroup
	pumpCtx, stopPump := context.WithCancel(controlCtx)
	defer func() { stopPump(); pumping.Wait() }()
	bufferedPCM := func(b []byte) (int, error) {
		startPCM.Do(func() { pumping.Add(1); go func() { defer pumping.Done(); source.pump(pumpCtx, readPCM) }() })
		return source.read(b)
	}
	var session avdtpSession
	defer session.close()
	for {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func(stream ipc.NativeStream) {
			defer realtime.Audio("native-stream")()
			session.onDelay = func(delay uint16) {
				_ = events.Write(ipc.Event{Ev: ipc.EventNativeDelay, Native: &stream, Status: &ipc.EngineStatus{SinkDelay100us: uint32(delay)}})
			}
			ready := func(kbps int) error {
				playingStream.Store(true)
				if address != 0 {
					budsOnce.Do(func() {
						go watchBudsStatus(controlCtx, address, cfg.BudsProtocol, cfg.BudsCommands, equalizers, noiseModes, func(status buds.Status) {
							ev := ipc.Event{Ev: ipc.EventNativeBattery, Equalizer: status.Equalizer, NoiseControl: status.NoiseControl}
							if status.Level.Known() {
								ev.Battery = &status.Level
							}
							_ = events.Write(ev)
						}, func() {
							now := time.Now().UnixMilli()
							last := lastPause.Load()
							if playingStream.Load() && controlCtx.Err() == nil && now-last >= 2000 && lastPause.CompareAndSwap(last, now) {
								fmt.Fprintln(out, "Buds removed: sending media Pause")
								handleMediaKey(bt.MediaPause)
							}
						})
					})
				}
				return events.Write(ipc.Event{Ev: ipc.EventNativeReady, Native: &stream, BitrateKbps: kbps})
			}
			render := renderPCM{onPCM: func() { _ = events.Write(ipc.Event{Ev: ipc.EventNativePCM, Native: &stream}) }, session: &session, out: out, read: bufferedPCM, trimSource: source.trim, activity: activity, gain: func() float32 {
				return volume.gain(readGain)
			}}
			err := render.stream(ctx, cfg.Path, stream, ready, linkLost, capabilities)
			playingStream.Store(false)
			done <- err
		}(stream)
		for {
			select {
			case err := <-released:
				if err != nil {
					cancel()
					<-done
					return err
				}
				released = nil
				continue
			case err := <-done:
				cancel()
				return err
			case next, open := <-commands:
				cancel()
				err := <-done
				if !open {
					if errors.Is(err, context.Canceled) {
						err = nil
					}
					return errors.Join(readErr, err)
				}
				if err != nil && !errors.Is(err, context.Canceled) {
					return err
				}
				stream = next
			}
			break
		}
	}
}
