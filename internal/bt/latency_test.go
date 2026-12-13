package bt

import "testing"

func TestLinkLossBypassesFullNotificationQueue(t *testing.T) {
	s := stackT{events: make(chan Event, 1), linkLost: make(chan struct{}, 1)}
	s.events <- Event{}
	s.emit(Event{Kind: EvDisconnected})
	s.emit(Event{Kind: EvStreamReleased})
	select {
	case <-s.linkLost:
	default:
		t.Fatal("lost disconnect")
	}
}

func TestLinkLossCancelsBothStreamWaiters(t *testing.T) {
	a, b := make(chan error, 1), make(chan error, 1)
	s := stackT{streamCh: a, startCh: b}
	s.cancelStreamWaits(ErrNotReady)
	for _, ch := range []chan error{a, b} {
		select {
		case err := <-ch:
			if err != ErrNotReady {
				t.Fatal(err)
			}
		default:
			t.Fatal("stream waiter still blocked")
		}
	}
	if s.streamCh != nil || s.startCh != nil {
		t.Fatal("stale waiters")
	}
}

func TestHardwareMuteConfirmation(t *testing.T) {
	v := volPump{sent: 0}
	if !v.accept(0) || !v.zeroConfirmed.Load() {
		t.Fatal("missing confirmation")
	}
	v.reset()
	if v.zeroConfirmed.Load() {
		t.Fatal("stale after disconnect")
	}
	v.sent = 0
	if v.accept(1) || v.zeroConfirmed.Load() {
		t.Fatal("nonzero accepted")
	}
}
