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

func TestDrainAndStopHardCeilingAndStuckSnapshot(t *testing.T) {
	sw, err := newSwitcher("127.0.0.1:2148", "127.0.0.1:2443", "127.0.0.1:2149", "127.0.0.1:2444", slotB)
	if err != nil {
		t.Fatalf("newSwitcher: %v", err)
	}
	stopped := make(chan slotID, 1)
	d := newAutoDeployer(sw, t.TempDir(), "")
	d.drainInterval = 10 * time.Millisecond
	d.maxDrainWait = 250 * time.Millisecond
	d.stopHook = func(s slotID) {
		stopped <- s
	}

	sw.slots[slotA].httpActive.Store(2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.drainAndStop(ctx, slotA, 20*time.Millisecond)

	// Past soft timeout (20ms) but before hard ceiling (250ms), snapshot should report draining + stuck.
	deadline := time.Now().Add(220 * time.Millisecond)
	var sawStuck bool
	for time.Now().Before(deadline) {
		snap := d.snapshot()
		if snap.DrainingSlot == string(slotA) && snap.DrainStuck {
			sawStuck = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sawStuck {
		t.Fatalf("expected snapshot to report drainingSlot=a and drainStuck=true, got %+v", d.snapshot())
	}

	// Hard ceiling (250ms) must force stop even while httpActive > 0.
	select {
	case s := <-stopped:
		if s != slotA {
			t.Fatalf("expected slotA forced stop, got %s", s)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("expected slotA to be forced stopped after maxDrainWait")
	}
}

func TestDrainAndStopSkipsSupersededProcess(t *testing.T) {
	sw, err := newSwitcher("127.0.0.1:2148", "127.0.0.1:2443", "127.0.0.1:2149", "127.0.0.1:2444", slotB)
	if err != nil {
		t.Fatalf("newSwitcher: %v", err)
	}
	d := newAutoDeployer(sw, t.TempDir(), "")
	d.drainInterval = 10 * time.Millisecond

	oldProc := &slotProcess{pid: 1001, done: make(chan struct{})}
	newProc := &slotProcess{pid: 1002, done: make(chan struct{})}
	d.procs[slotA] = newProc

	stopped := make(chan slotID, 1)
	d.stopHook = func(s slotID) { stopped <- s }

	d.drainAndStopProc(context.Background(), slotA, oldProc, "", 50*time.Millisecond)

	select {
	case s := <-stopped:
		t.Fatalf("expected superseded oldProc drain NOT to stop new slot %s", s)
	default:
	}
	if d.procs[slotA] != newProc {
		t.Fatal("expected newProc to remain registered in slotA")
	}
}
