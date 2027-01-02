package logclean

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweepRemovesOnlyExpiredLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().In(time.Local)
	day := func(offset int) string { return now.AddDate(0, 0, offset).Format("2006-01-02") }
	hang := func(offset int) string { return now.AddDate(0, 0, offset).Format("20060102") }

	files := map[string]bool{ // true = should be removed with 7-day retention
		"yellowsocks-gui_INFO_" + day(-30) + ".log":         true,
		"default_DEBUG_" + day(-8) + ".log":                 true,
		"yellowsocks-watchdog_WARN_" + day(-7) + ".log":     true,
		"yellowsocks-gui_INFO_" + day(-6) + ".log":          false,
		"yellowsocks-gui_INFO_" + day(0) + ".log":           false,
		"tray-hang-" + hang(-12) + "-001551.log":            true,
		"tray-hang-" + hang(-1) + "-104515.log":             false,
		"config.yaml":                                       false,
		"settings.json":                                     false,
		"stats.json":                                        false,
		"yellowsocks-gui.exe":                               false,
		"yellowsocks-gui.stderr":                            false,
		"yellowsocks-gui.bak-20261205-1440.exe":             false,
	}
	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	res := Sweep(dir, 7)
	wantRemoved := 0
	for name, wantGone := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		gotGone := os.IsNotExist(err)
		if gotGone != wantGone {
			t.Errorf("%s: removed=%v, want %v", name, gotGone, wantGone)
		}
		if wantGone {
			wantRemoved++
		}
	}
	if res.Removed != wantRemoved || res.Bytes != int64(wantRemoved) {
		t.Errorf("result = %+v, want Removed=%d Bytes=%d", res, wantRemoved, wantRemoved)
	}
}

func TestSweepDefaultRetentionAndMissingDir(t *testing.T) {
	if res := Sweep(filepath.Join(t.TempDir(), "missing"), 0); res.Removed != 0 {
		t.Errorf("missing dir: %+v", res)
	}
	dir := t.TempDir()
	old := time.Now().AddDate(0, 0, -DefaultRetentionDays).Format("2006-01-02")
	name := "default_INFO_" + old + ".log"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("log"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := Sweep(dir, 0); res.Removed != 1 || res.Bytes != 3 {
		t.Errorf("default retention sweep = %+v, want 1 file / 3 bytes", res)
	}
}
