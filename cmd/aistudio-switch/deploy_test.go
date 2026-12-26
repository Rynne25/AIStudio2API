package main

import (
	"context"
	"testing"
	"time"
)

func TestDrainAndStopStopsAfterTimeoutOnceIdle(t *testing.T) {
	sw, err := newSwitcher("127.0.0.1:2148", "127.0.0.1:2443", "127.0.0.1:2149", "127.0.0.1:2444", slotB)
	if err != nil {
		t.Fatalf("newSwitcher: %v", err)
	}
	stopped := make(chan slotID, 1)
	d := newAutoDeployer(sw, t.TempDir(), "")
	d.drainInterval = 10 * time.Millisecond
	d.stopHook = func(s slotID) {
		stopped <- s
	}

	sw.slots[slotA].httpActive.Store(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.drainAndStop(ctx, slotA, 25*time.Millisecond)

	// Must remain alive while active connection is present, even past the initial drain timeout.
	select {
	case s := <-stopped:
		t.Fatalf("slot %s stopped while still active", s)
	case <-time.After(60 * time.Millisecond):
	}

	// Once idle, it must stop promptly.
	sw.slots[slotA].httpActive.Store(0)
	select {
	case s := <-stopped:
		if s != slotA {
			t.Fatalf("expected slotA stopped, got %s", s)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("slotA was not stopped after draining to zero")
	}
}

func TestDrainAndStopStopsImmediatelyWhenIdle(t *testing.T) {
	sw, err := newSwitcher("127.0.0.1:2148", "127.0.0.1:2443", "127.0.0.1:2149", "127.0.0.1:2444", slotB)
	if err != nil {
		t.Fatalf("newSwitcher: %v", err)
	}
	stopped := make(chan slotID, 1)
	d := newAutoDeployer(sw, t.TempDir(), "")
	d.drainInterval = 10 * time.Millisecond
	d.stopHook = func(s slotID) {
		stopped <- s
	}

	d.drainAndStop(context.Background(), slotA, 100*time.Millisecond)
	select {
	case s := <-stopped:
		if s != slotA {
			t.Fatalf("expected slotA stopped, got %s", s)
		}
	default:
		t.Fatalf("expected slotA to stop immediately when idle")
	}
}
