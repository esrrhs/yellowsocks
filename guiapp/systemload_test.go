package guiapp

import "testing"

func TestBusyFromSystemTimes(t *testing.T) {
	// kernel time includes idle time; 100% busy has idle unchanged.
	util, ok := busyFromSystemTimes(100, 500, 200, 100, 600, 210)
	if !ok {
		t.Fatal("valid busy sample rejected")
	}
	if util != 1 {
		t.Fatalf("100%% busy sample gave %.3f, want 1", util)
	}
	// Half of total time idle: total = 100 kernel + 100 user = 200; idle = 100.
	util, ok = busyFromSystemTimes(100, 500, 200, 200, 600, 300)
	if !ok || util != 0.5 {
		t.Fatalf("half-idle sample gave %.3f (ok=%v), want 0.5", util, ok)
	}
	// Idle delta can equal the total on an idle machine but never exceed it
	// except through counter quirks; clamp to 0 instead of going negative.
	util, ok = busyFromSystemTimes(100, 500, 200, 500, 600, 300)
	if !ok || util != 0 {
		t.Fatalf("all-idle sample gave %.3f (ok=%v), want 0", util, ok)
	}
	if _, ok := busyFromSystemTimes(100, 500, 200, 100, 500, 200); ok {
		t.Fatal("zero-delta sample accepted")
	}
	if _, ok := busyFromSystemTimes(100, 500, 200, 100, 400, 200); ok {
		t.Fatal("wrapped counters accepted")
	}
}
