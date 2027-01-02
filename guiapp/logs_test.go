package guiapp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneOldLogs(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)

	files := map[string]bool{
		// Expired (strictly older than 7 days before 2027-01-02, i.e. < 2026-12-26)
		"yellowsocks-gui_INFO_2026-12-25.log":        true,
		"yellowsocks-tun-helper_WARN_2026-12-01.log": true,
		"default_DEBUG_2026-11-30.log":               true,
		// Within retention window (2026-12-26 .. 2027-01-02)
		"yellowsocks-gui_ERROR_2026-12-26.log": false,
		"default_INFO_2026-12-30.log":          false,
		"yellowsocks-gui_INFO_2027-01-02.log":  false,
		// Unrelated files must never be removed
		"custom_app_2020-01-01.log":        false,
		"yellowsocks-gui_INFO_bad.log":     false,
		"yellowsocks-gui_UNKNOWN_2020.log": false,
		"config.yaml":                      false,
	}

	for name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	removed := pruneOldLogs(dir, 7, now)
	if removed != 3 {
		t.Fatalf("removed = %d, want 3", removed)
	}

	for name, wantRemoved := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		gotRemoved := os.IsNotExist(err)
		if gotRemoved != wantRemoved {
			t.Errorf("%s: removed=%v, want %v (err=%v)", name, gotRemoved, wantRemoved, err)
		}
	}
}
