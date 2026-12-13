package bt

/*
#include "goshim.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"sscv2/internal/i18n"
	"sscv2/internal/realtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	initTimeout    = 30 * time.Second
	connectTimeout = 30 * time.Second // includes paging, authentication and A2DP discovery
	streamTimeout  = 10 * time.Second
	callTimeout    = 5 * time.Second
)

// timer ids (shim.c has 8 slots)
const (
	timerVolRetry = iota
	timerMouseRetry
	timerVolReady
	timerBudsRead
	timerBudsRemoval
)

var (
	ErrNotReady  = i18n.Error("Bluetooth-стек не запущен", "the Bluetooth stack is not running")
	ErrTimeout   = i18n.Error("истекло время ожидания", "timed out")
	ErrNoCodec   = i18n.Error("наушники не поддерживают выбранный кодек", "the headphones do not support the chosen codec")
	errCancelled = i18n.Error("отменено", "cancelled")
)

type mpkt struct {
	data     [1024]byte
	n        int
	ts       uint32
	marker   bool
	queued   time.Time
	admitted time.Time
}

type stackT struct {
	linkLost                                            chan struct{}
	delay                                               atomic.Uint32
	expired, late, full, oversize, sendError, lastError atomic.Uint32
	waitAge, sendAge, sendInterval                      realtime.Histogram
	lastSend                                            time.Time    // BTstack thread only
	mediaAge                                            atomic.Int64 // maximum packet age in nanoseconds

	logf   func(string, ...any)
	keys   KeyStore
	opts   Options
	events chan Event

	localAddr Addr

	// cross-thread posting
	qmu         sync.Mutex
	queue       []func()
	kickPending atomic.Bool
	loopRunning atomic.Bool
	loopDone    chan struct{}

	hciReady atomic.Bool
	initCh   chan struct{}
	offCh    chan struct{}
	initTick time.Time
	powerErr error

	// ---- BTstack thread state ----
	connectCh chan error
	streamCh  chan error
	startCh   chan error
	discCh    chan error
	releaseCh chan error
	inquiryCh chan error
	scanMu    sync.Mutex

	a2dpCid, avrcpCid         uint16
	localSeid, remoteSeid     uint8
	sbcSeid, aacSeid, sscSeid uint8
	caps                      RemoteCaps
	remote                    Addr
	hasRemote                 bool
	found                     []Found
	inquiring                 bool

	// ---- shared ----
	aclHandle atomic.Uint32
	connected atomic.Bool
	streaming atomic.Bool
	avrcpUp   atomic.Bool
	mtu       atomic.Uint32
	codec     atomic.Int32
	// remoteCfg: the headphones configured the stream themselves (they
	// connected to us); codec in remoteCodec. Reset by Configure/Connect.
	remoteCfg   atomic.Bool
	remoteCodec atomic.Int32
	aacRate     atomic.Uint32
	// sscCfg: capability byte of the SSC configuration in force (0x0C basic,
	// 0x0E with the 96 kHz UHQ bit), whoever set it
	sscCfg atomic.Uint32

	// media queue: encoder goroutine -> BTstack thread
	mqmu      sync.Mutex
	mq        [64]mpkt
	mqHead    int
	mqTail    int
	mqCount   int
	mqReq     atomic.Bool
	sendFails atomic.Uint32
	sentOK    atomic.Uint64
	txBuf     mpkt

	vol   volPump
	mouse mouseBridge
	buds  budsConnection
}

var stack = &stackT{
	logf:     func(string, ...any) {},
	events:   make(chan Event, 64),
	linkLost: make(chan struct{}, 1),
}

// Link transitions must survive a full notification queue.
func LinkLost() <-chan struct{} { return stack.linkLost }
func SinkDelay() uint32         { return stack.delay.Load() }
func (s *stackT) emit(e Event) {
	if e.Kind == EvDisconnected || e.Kind == EvStreamReleased {
		select {
		case s.linkLost <- struct{}{}:
		default:
		}
		return
	}
	select {
	case s.events <- e:
	default:
		s.logf("bt: event queue full, dropped %d", e.Kind)
	}
}

// Events delivers asynchronous notifications (volume, disconnect, keys).
func Events() <-chan Event { return stack.events }

// ---- posting work to the BTstack thread -----------------------------------

func (s *stackT) call(f func()) {
	s.qmu.Lock()
	s.queue = append(s.queue, f)
	s.qmu.Unlock()
	if s.loopRunning.Load() && !s.kickPending.Swap(true) {
		C.ssc_kick()
	}
}

func (s *stackT) drain() {
	s.kickPending.Store(false)
	s.qmu.Lock()
	q := s.queue
	s.queue = nil
	s.qmu.Unlock()
	for _, f := range q {
		f()
	}
}

// callSync runs f on the BTstack thread and waits for it.
func (s *stackT) callSync(f func()) error {
	return s.callSyncWithin(f, callTimeout)
}

func (s *stackT) callSyncWithin(f func(), timeout time.Duration) error {
	if !s.loopRunning.Load() {
		return ErrNotReady
	}
	done := make(chan struct{})
	var state atomic.Int32 // 0 queued, 1 executing, 2 cancelled
	s.call(func() {
		if state.CompareAndSwap(0, 1) {
			f()
		}
		close(done)
	})
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		if state.CompareAndSwap(0, 2) {
			return ErrTimeout
		}
		// An executing callback may still write caller-owned results. Join it
		// rather than returning those results while they are being modified.
		<-done
		return nil
	}
}

func sig(ch chan error, err error) {
	if ch == nil {
		return
	}
	select {
	case ch <- err:
	default:
	}
}

func wait(ctx context.Context, ch chan error, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case err := <-ch:
		return err
	case <-t.C:
		return ErrTimeout
	case <-ctx.Done():
		return errCancelled
	}
}

// ---- lifecycle --------------------------------------------------------------

var localName *C.char // BTstack keeps the pointer

// Start brings BTstack up on the WinUSB adapter and waits for HCI_STATE_WORKING.
func Start(o Options) error {
	s := stack
	if s.loopRunning.Load() {
		return errors.New(i18n.T("стек уже запущен", "the stack is already running"))
	}
	if o.Logf != nil {
		s.logf = o.Logf
	}
	s.keys = o.Keys
	s.opts = o
	s.initCh = make(chan struct{})
	s.offCh = make(chan struct{})
	s.loopDone = make(chan struct{})
	started := make(chan struct{})
	go s.loop(started)
	<-started
	if s.powerErr != nil {
		Shutdown()
		return s.powerErr
	}
	select {
	case <-s.initCh:
		return nil
	case <-time.After(initTimeout):
		Shutdown()
		return fmt.Errorf(i18n.T("адаптер не ответил за %s (WinUSB? прошивка?)", "the adapter did not answer within %s (WinUSB? firmware?)"), initTimeout)
	}
}

func (s *stackT) loop(started chan struct{}) {
	defer realtime.Audio("bluetooth")()
	defer close(s.loopDone)
	input := make(chan mouseReport, 64)
	s.mouse.input = input
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		var buttons uint32
		for report := range input {
			injectMouse(report, buttons)
			buttons = report.buttons
		}
		injectMouse(mouseReport{}, buttons)
	}()
	defer func() {
		close(input)
		select {
		case <-inputDone:
		case <-time.After(250 * time.Millisecond):
		}
	}()

	C.btstack_memory_init()
	C.btstack_run_loop_init(C.btstack_run_loop_windows_get_instance())
	verbose := C.int(0)
	if s.opts.Verbose {
		verbose = 1
	}
	C.ssc_log_init(verbose)
	if s.opts.Debug {
		applyDebug(s, true)
	}

	for _, id := range s.opts.USBIDs {
		C.hci_transport_usb_add_device(C.uint16_t(id[0]), C.uint16_t(id[1]))
	}
	C.hci_init(C.hci_transport_usb_instance(), nil)
	C.ssc_use_go_link_key_db()

	// SSP "Just Works" with general bonding so new keys are kept.
	C.gap_ssp_set_io_capability(C.SSP_IO_CAPABILITY_NO_INPUT_NO_OUTPUT)
	C.gap_ssp_set_authentication_requirement(C.SSP_IO_AUTHREQ_MITM_PROTECTION_NOT_REQUIRED_GENERAL_BONDING)
	name := s.opts.LocalName
	if name == "" {
		name = "SSCv2"
	}
	if localName == nil {
		localName = C.CString(name)
	}
	C.gap_set_local_name(localName)
	C.gap_set_class_of_device(0x200414) // Audio / Loudspeaker
	C.gap_set_allow_role_switch(true)   // many headphones want to be master
	C.gap_set_default_link_policy_settings(0x0005)
	C.gap_set_page_timeout(0x2000) // 5.12 s before the engine can retry paging

	C.l2cap_init()
	C.rfcomm_init()
	C.sdp_init()

	if s.opts.Mouse != nil {
		s.mouse.setup(s, s.opts.Mouse)
	} else if s.opts.ClassicMouse != nil {
		s.mouse.setupClassic(s, *s.opts.ClassicMouse)
	}

	C.a2dp_source_init()
	C.avrcp_init()
	C.avrcp_controller_init()
	C.avrcp_target_init()
	C.ssc_register_handlers()
	C.ssc_register_sdp()

	var sbc, aac, ssc C.uint8_t
	withSSC := C.int(0)
	if s.opts.EnableSSC {
		withSSC = 1
	}
	C.ssc_register_endpoints(&sbc, &aac, &ssc, withSSC)
	s.sbcSeid, s.aacSeid, s.sscSeid = uint8(sbc), uint8(aac), uint8(ssc)
	s.logf("bt: endpoints SBC=%d AAC=%d SSC=%d", s.sbcSeid, s.aacSeid, s.sscSeid)

	s.initTick = time.Now()
	if rc := C.hci_power_control(C.HCI_POWER_ON); rc != 0 {
		s.logf("bt: hci_power_control(ON) failed: %d (adapter busy or not WinUSB?)", int(rc))
		s.powerErr = fmt.Errorf(i18n.T("адаптер не открылся (код %d) - занят другим процессом или не в режиме WinUSB", "could not open the adapter (code %d) - used by another process or not in WinUSB mode"), int(rc))
	}

	s.loopRunning.Store(true)
	close(started)
	// Work posted before the loop ran: process it now.
	s.kickPending.Store(true)
	C.ssc_kick()

	C.btstack_run_loop_execute()
	s.loopRunning.Store(false)
	s.logf("bt: run loop exited")
}

// Shutdown powers the controller off (releasing the USB device) and stops
// the run loop.
func Shutdown() {
	s := stack
	if !s.loopRunning.Load() {
		return
	}
	s.streaming.Store(false)
	if s.hciReady.Load() {
		cancelled := make(chan struct{})
		s.call(func() {
			m := &s.mouse
			m.stopping = true
			if m.connecting {
				// Cancel the pending LE create while HCI is still working.
				// Halting would otherwise try to disconnect handle 0xFFFF.
				m.cancelDone = cancelled
				C.gap_connect_cancel()
			} else {
				close(cancelled)
			}
		})
		select {
		case <-cancelled:
		case <-time.After(150 * time.Millisecond):
			s.logf("bt: pending mouse connection did not cancel before HCI power off")
		}
		s.call(func() { C.hci_power_control(C.HCI_POWER_OFF) })
		select {
		case <-s.offCh:
		case <-time.After(5 * time.Second):
			s.logf("bt: HCI power off timed out")
		}
	}
	s.call(func() { flushDump(); C.btstack_run_loop_trigger_exit() })
	select {
	case <-s.loopDone:
	case <-time.After(5 * time.Second):
		s.logf("bt: run loop did not exit")
	}
}

// RedirectCStdout sends C-level printf output to path.
func RedirectCStdout(path string) error {
	p := C.CString(path)
	defer C.free(unsafe.Pointer(p))
	if C.ssc_redirect_stdout(p) != 0 {
		return errors.New("freopen failed")
	}
	return nil
}

// Ready reports whether HCI is up.
func Ready() bool { return stack.hciReady.Load() }

// LocalAddr is the controller's BD_ADDR (valid after Start).
func LocalAddr() Addr { return stack.localAddr }

// ---- inquiry ----------------------------------------------------------------

// Scan runs a GAP inquiry for about `d` and returns what answered.
func Scan(ctx context.Context, d time.Duration) ([]Found, error) {
	s := stack
	if !s.hciReady.Load() {
		return nil, ErrNotReady
	}
	if !s.scanMu.TryLock() {
		return nil, i18n.Error("поиск Bluetooth уже выполняется", "Bluetooth discovery is already running")
	}
	defer s.scanMu.Unlock()
	units := int(d.Seconds()*10+12) / 13 // 1.28 s units
	if units < 3 {
		units = 3
	}
	if units > 30 {
		units = 30
	}
	ch := make(chan error, 1)
	var rc C.int
	err := s.callSync(func() {
		s.found = nil
		s.inquiring = true
		s.inquiryCh = ch
		rc = C.gap_inquiry_start(C.uint8_t(units))
		if rc != 0 {
			s.inquiring = false
		}
	})
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return nil, fmt.Errorf("gap_inquiry_start: %d", int(rc))
	}
	err = wait(ctx, ch, time.Duration(units)*1280*time.Millisecond+5*time.Second)
	var out []Found
	_ = s.callSync(func() {
		if s.inquiring {
			C.gap_inquiry_stop()
			s.inquiring = false
		}
		s.inquiryCh = nil
		out = append(out, s.found...)
	})
	if err != nil && err != ErrTimeout {
		return out, err
	}
	return out, nil
}

// ---- A2DP -------------------------------------------------------------------

// Connect opens the A2DP signalling channel to addr (pairing if needed)
// and discovers the sink's codecs.
func Connect(ctx context.Context, addr Addr) (RemoteCaps, error) {
	s := stack
	if !s.hciReady.Load() {
		return RemoteCaps{}, ErrNotReady
	}
	ch := make(chan error, 1)
	var rc C.uint8_t
	var already bool
	err := s.callSync(func() {
		if s.connected.Load() && s.hasRemote && s.remote == addr {
			already = true // the headphones connected by themselves
			return
		}
		s.remote, s.hasRemote = addr, true
		s.caps = RemoteCaps{}
		s.remoteCfg.Store(false)
		s.aacRate.Store(0)
		s.connectCh = ch
		s.connected.Store(false)
		s.streaming.Store(false)
		s.resetMedia()
		a := addr
		var cid C.uint16_t
		rc = C.a2dp_source_establish_stream((*C.uint8_t)(unsafe.Pointer(&a[0])), &cid)
		s.a2dpCid = uint16(cid)
	})
	if err != nil {
		return RemoteCaps{}, err
	}
	if already {
		var caps RemoteCaps
		_ = s.callSync(func() { caps = s.caps })
		return caps, nil
	}
	// 0x0C: the headphones are setting up A2DP themselves right now; the
	// capability discovery of that connection completes our wait.
	if rc != 0 && rc != C.ERROR_CODE_COMMAND_DISALLOWED {
		return RemoteCaps{}, fmt.Errorf("a2dp_source_establish_stream: 0x%02X", uint8(rc))
	}
	s.logf("bt: connecting to %s ...", addr)
	if err := wait(ctx, ch, connectTimeout); err != nil {
		return RemoteCaps{}, fmt.Errorf(i18n.T("подключение к %s: %w", "connecting to %s: %w"), addr, err)
	}
	var caps RemoteCaps
	_ = s.callSync(func() { caps = s.caps })
	return caps, nil
}

// Configure sets the stream configuration for codec and waits until the
// stream is established. Returns the media payload MTU.
func Configure(ctx context.Context, codec Codec, sampleRate uint32, channels uint8, aacBitrate uint32) (int, error) {
	s := stack
	if !s.connected.Load() {
		return 0, ErrNotReady
	}
	ch := make(chan error, 1)
	var rc C.uint8_t
	var noCodec bool
	err := s.callSync(func() {
		if !s.connected.Load() || s.a2dpCid == 0 {
			sig(ch, ErrNotReady)
			return
		}
		var local, remote uint8
		switch codec {
		case CodecAAC:
			local, remote, noCodec = s.aacSeid, s.caps.AACSeid, !s.caps.AAC
		case CodecSSC:
			local, remote, noCodec = s.sscSeid, s.caps.SSCSeid, !s.caps.SSC
		default:
			local, remote, noCodec = s.sbcSeid, s.caps.SBCSeid, !s.caps.SBC
		}
		if noCodec || local == 0 || remote == 0 {
			noCodec = true
			return
		}
		s.localSeid, s.remoteSeid = local, remote
		s.streamCh = ch
		s.codec.Store(int32(codec))
		cid := C.uint16_t(s.a2dpCid)
		switch codec {
		case CodecAAC:
			rc = C.ssc_set_config_aac(cid, C.uint8_t(local), C.uint8_t(remote), C.uint32_t(sampleRate), C.uint8_t(channels), C.uint32_t(aacBitrate))
		case CodecSSC:
			// Like the phone (A2dpCodecConfigSsc::setCodecConfig): 24-bit
			// 48 kHz (0x04) plus the sink's "no bitrate limit" bit (0x08).
			cap := C.uint8_t(C.SSC_CAP_BASIC)
			if s.caps.SSCCap != 0 {
				cap = C.uint8_t(0x04 | s.caps.SSCCap&0x08)
			}
			if sampleRate == 88200 || sampleRate == 96000 {
				// phone: UHQ v2 (0x02) plus the sink's 0x08 bit
				cap = C.uint8_t(0x02 | 0x08)
				if s.caps.SSCCap != 0 {
					cap = C.uint8_t(0x02 | s.caps.SSCCap&0x08)
				}
			}
			if s.opts.SSCCap != 0 {
				cap = C.uint8_t(s.opts.SSCCap) // experiments (ctl ssccap)
			}
			rc = C.ssc_set_config_ssc(cid, C.uint8_t(local), C.uint8_t(remote), cap)
		default:
			rc = C.ssc_set_config_sbc(cid, C.uint8_t(local), C.uint8_t(remote), C.uint16_t(sampleRate), C.uint8_t(channels))
		}
		if rc != 0 {
			s.streamCh = nil
		}
	})
	if err != nil {
		return 0, err
	}
	if noCodec {
		return 0, ErrNoCodec
	}
	if rc != 0 {
		return 0, fmt.Errorf("set_config %s: 0x%02X", codec, uint8(rc))
	}
	if err := wait(ctx, ch, streamTimeout); err != nil {
		return 0, fmt.Errorf(i18n.T("настройка потока %s: %w", "setting up the %s stream: %w"), codec, err)
	}
	return int(s.mtu.Load()), nil
}

// RemoteConfigured reports a stream the headphones configured themselves
// (they connected to us): its codec and payload size.
func RemoteConfigured() (Codec, int, bool) {
	s := stack
	if !s.remoteCfg.Load() || !s.connected.Load() {
		return 0, 0, false
	}
	return Codec(s.remoteCodec.Load()), int(s.mtu.Load()), true
}

// SSCConfig is the capability byte of the configured SSC stream (0 if none).
func SSCConfig() uint8 { return uint8(stack.sscCfg.Load()) }

// AACSampleRate is the frequency from the last AAC SetConfiguration.
func AACSampleRate() int { return int(stack.aacRate.Load()) }

// StartStream sends AVDTP START and waits for it.
func StartStream(ctx context.Context) error {
	s := stack
	if !s.connected.Load() {
		return ErrNotReady
	}
	ch := make(chan error, 1)
	var rc C.uint8_t
	if err := s.callSync(func() {
		if !s.connected.Load() || s.a2dpCid == 0 {
			sig(ch, ErrNotReady)
			return
		}
		s.startCh = ch
		rc = C.a2dp_source_start_stream(C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid))
		if rc != 0 {
			s.startCh = nil
		}
	}); err != nil {
		return err
	}
	if rc != 0 {
		return fmt.Errorf("start_stream: 0x%02X", uint8(rc))
	}
	return wait(ctx, ch, streamTimeout)
}

// StopStream suspends the stream (AVDTP SUSPEND).
func StopStream() {
	s := stack
	if !s.streaming.Load() {
		return
	}
	_ = s.callSync(func() {
		C.a2dp_source_pause_stream(C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid))
	})
	s.streaming.Store(false)
}

// CloseStream releases the media channel while keeping AVDTP signaling open.
func CloseStream(ctx context.Context) error {
	s := stack
	ch := make(chan error, 1)
	var rc C.uint8_t
	if err := s.callSync(func() {
		if s.a2dpCid == 0 || s.localSeid == 0 {
			rc = 1
			return
		}
		rc = C.avdtp_source_stop_stream(C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid))
		if rc == 0 {
			s.releaseCh = ch
			s.streaming.Store(false)
			s.resetMedia()
		}
	}); err != nil {
		return err
	}
	if rc != 0 {
		return fmt.Errorf("AVDTP CLOSE: 0x%02X", uint8(rc))
	}
	err := wait(ctx, ch, streamTimeout)
	cleanupErr := s.callSync(func() {
		s.releaseCh = nil
		if err == nil {
			rc = C.ssc_prepare_stream_switch(C.uint16_t(s.a2dpCid))
		}
	})
	if err != nil {
		return err
	}
	if cleanupErr != nil {
		return cleanupErr
	}
	if rc != 0 {
		return fmt.Errorf("prepare AVDTP switch: 0x%02X", uint8(rc))
	}
	return nil
}

func ACLHandle() uint32 { return stack.aclHandle.Load() }

// Disconnect closes the A2DP (and AVRCP) connection.
func Disconnect() {
	s := stack
	if !s.loopRunning.Load() {
		return
	}
	StopStream()
	ch := make(chan error, 1)
	var had bool
	_ = s.callSync(func() {
		s.clearBudsStatus()
		if s.a2dpCid == 0 {
			return
		}
		had = true
		s.discCh = ch
		C.a2dp_source_disconnect(C.uint16_t(s.a2dpCid))
	})
	if had {
		_ = wait(context.Background(), ch, 5*time.Second)
	}
	s.connected.Store(false)
	s.streaming.Store(false)
}

// Connected / Streaming state.
func Connected() bool { return stack.connected.Load() }
func Streaming() bool { return stack.streaming.Load() }

// Stats returns (queued packets, failures since last call, packets sent).
func Stats() (int, uint32, uint64) {
	s := stack
	s.mqmu.Lock()
	q := s.mqCount
	s.mqmu.Unlock()
	return q, s.sendFails.Swap(0), s.sentOK.Load()
}

func DiscardQueuedMedia() { stack.resetMedia() }

func (s *stackT) resetMedia() {
	s.mqmu.Lock()
	s.mqHead, s.mqTail, s.mqCount = 0, 0, 0
	s.mqmu.Unlock()
}

// SendMedia queues one RTP payload (codec frames; AAC/SSC raw, SBC with its
// 1-byte header already prepended). Safe from any goroutine.
func SendMedia(payload []byte, timestamp uint32, captured time.Time) bool {
	return SendMediaFrame(payload, timestamp, 0, captured)
}

// SendMediaFrame enqueues a whole access unit, optionally fragmented to fit
// the transport. Only the last fragment carries the RTP marker.
func SendMediaFrame(payload []byte, timestamp uint32, fragmentSize int, captured time.Time) bool {
	s := stack
	s.mqmu.Lock()
	if !s.streaming.Load() {
		s.mqmu.Unlock()
		return false
	}
	now := time.Now()
	s.discardStaleMedia(now.Add(-s.maxMediaAge()))
	stale := captured.Before(now.Add(-s.maxMediaAge()))
	ok := !stale && s.enqueueMediaFrame(payload, timestamp, fragmentSize, captured)
	if stale {
		s.late.Add(1)
	} else if !ok {
		s.full.Add(1)
	}
	s.mqmu.Unlock()
	if !ok {
		s.sendFails.Add(1)
		return false
	}

	if !s.mqReq.Swap(true) {
		s.call(func() {
			s.mqReq.Store(false)
			if s.streaming.Load() && s.a2dpCid != 0 {
				C.a2dp_source_stream_endpoint_request_can_send_now(C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid))
			}
		})
	}
	return true
}

// enqueueMediaFrame requires mqmu. Reserve all slots before publishing any.
func (s *stackT) enqueueMediaFrame(payload []byte, ts uint32, fragmentSize int, captured time.Time) bool {
	if len(payload) == 0 || fragmentSize < 0 {
		return false
	}
	marker := fragmentSize > 0
	if fragmentSize == 0 {
		fragmentSize = len(payload)
	}
	if min(fragmentSize, len(payload)) > len(s.mq[0].data) || 1+(len(payload)-1)/fragmentSize > len(s.mq)-s.mqCount {
		return false
	}
	for len(payload) > 0 {
		n := min(fragmentSize, len(payload))
		slot := &s.mq[s.mqHead]
		slot.n = copy(slot.data[:], payload[:n])
		slot.ts = ts
		slot.queued = captured
		slot.admitted = time.Now()
		payload = payload[n:]
		slot.marker = marker && len(payload) == 0
		s.mqHead = (s.mqHead + 1) % len(s.mq)
		s.mqCount++
	}
	return true
}

// Allow three codec frames for capture, encoding and transport queueing.
func SetMediaPeriod(frames, rate int) {
	stack.mediaAge.Store(int64(3 * time.Second * time.Duration(frames) / time.Duration(rate)))
}
func (s *stackT) maxMediaAge() time.Duration {
	if d := s.mediaAge.Load(); d > 0 {
		return time.Duration(d)
	}
	return 70 * time.Millisecond
}

// discardStaleMedia requires mqmu. Discard every queued fragment sharing
// an expired RTP timestamp so a receiver does not get the tail alone.
func (s *stackT) discardStaleMedia(cutoff time.Time) {
	for s.mqCount > 0 && s.mq[s.mqTail].queued.Before(cutoff) {
		timestamp := s.mq[s.mqTail].ts
		for {
			s.mqTail = (s.mqTail + 1) % len(s.mq)
			s.mqCount--
			s.sendFails.Add(1)
			s.expired.Add(1)
			if s.mqCount == 0 || s.mq[s.mqTail].ts != timestamp {
				break
			}
		}
	}
}

// BTstack thread: send one queued packet.
func (s *stackT) canSendNow() {
	s.mqmu.Lock()
	s.discardStaleMedia(time.Now().Add(-s.maxMediaAge()))
	have := s.mqCount > 0
	if have {
		s.txBuf = s.mq[s.mqTail]
		s.mqTail = (s.mqTail + 1) % len(s.mq)
		s.mqCount--
	}
	more := s.mqCount > 0
	s.mqmu.Unlock()
	if have {
		s.waitAge.Observe(time.Since(s.txBuf.admitted))
		cid, seid := C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid)
		max := int(C.a2dp_max_media_payload_size(cid, seid))
		if max > 0 && s.txBuf.n <= max {
			mk := C.uint8_t(0)
			if s.txBuf.marker {
				mk = 1
			}
			st := C.a2dp_source_stream_send_media_payload_rtp(cid, seid, mk, C.uint32_t(s.txBuf.ts),
				(*C.uint8_t)(unsafe.Pointer(&s.txBuf.data[0])), C.uint16_t(s.txBuf.n))
			if st != 0 {
				s.sendError.Add(1)
				s.lastError.Store(uint32(st))
				s.sendFails.Add(1)
			} else {
				s.sentOK.Add(1)
				now := time.Now()
				s.sendAge.Observe(now.Sub(s.txBuf.queued))
				if !s.lastSend.IsZero() {
					s.sendInterval.Observe(now.Sub(s.lastSend))
				}
				s.lastSend = now
			}
		} else {
			s.oversize.Add(1)
			s.sendFails.Add(1)
		}
	}
	if more {
		C.a2dp_source_stream_endpoint_request_can_send_now(C.uint16_t(s.a2dpCid), C.uint8_t(s.localSeid))
	}
}

// ---- timers -----------------------------------------------------------------

func (s *stackT) onTimer(id int) {
	switch id {
	case timerVolRetry:
		s.vol.pump(s)
	case timerMouseRetry:
		s.mouse.connect(s)
	case timerBudsRead:
		s.closeBudsStatus()
	case timerBudsRemoval:
		s.confirmBudsRemoval()
	case timerVolReady:
		if !s.vol.ready {
			s.logf("volume: no level from Windows confirmed in 5 s - mirroring headphone changes anyway")
			s.vol.ready = true
		}
	}
}

func TransportStats() string {
	s := stack
	return fmt.Sprintf("rtpLate=%d expired=%d admission=%d oversize=%d rejected=%d status=0x%02x wait=%s age=%s interval=%s",
		s.late.Swap(0), s.expired.Swap(0), s.full.Swap(0), s.oversize.Swap(0), s.sendError.Swap(0), s.lastError.Swap(0),
		s.waitAge.Snapshot(), s.sendAge.Snapshot(), s.sendInterval.Snapshot())
}
