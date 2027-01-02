// Package logclean removes expired log files from a YellowSocks data
// directory. loggo writes one file per level per day, and the Windows GUI
// additionally writes tray-hang crash dumps, so a long-running installation
// otherwise accumulates files indefinitely.
package logclean

import (
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// DefaultRetentionDays is how many calendar days of logs are kept, including
// today. Older matching files are removed on startup and periodically.
const DefaultRetentionDays = 7

// Result summarises one sweep.
type Result struct {
	Removed int
	Bytes   int64
}

var (
	// loggo daily files: <prefix>_<LEVEL>_<YYYY-MM-DD>.log, e.g.
	// yellowsocks-gui_INFO_2026-12-03.log, default_DEBUG_2026-12-03.log,
	// yellowsocks-watchdog_WARN_2027-01-01.log.
	dailyLogRE = regexp.MustCompile(`^.+_[A-Za-z0-9]+_(\d{4}-\d{2}-\d{2})\.log$`)
	// GUI hang dumps: tray-hang-YYYYMMDD-HHMMSS.log.
	hangLogRE = regexp.MustCompile(`^tray-hang-(\d{8})-\d{6}\.log$`)
)

// logDate extracts the date encoded in a log filename, or reports false for
// files that are not dated logs (config.yaml, settings.json, stats.json,
// .exe, .stderr, backups, etc. are never touched).
func logDate(name string) (time.Time, bool) {
	if m := dailyLogRE.FindStringSubmatch(name); m != nil {
		if d, err := time.ParseInLocation("2006-01-02", m[1], time.Local); err == nil {
			return d, true
		}
	}
	if m := hangLogRE.FindStringSubmatch(name); m != nil {
		if d, err := time.ParseInLocation("20060102", m[1], time.Local); err == nil {
			return d, true
		}
	}
	return time.Time{}, false
}

// Sweep deletes dated log files in dir older than retentionDays calendar days.
// A non-positive retentionDays falls back to DefaultRetentionDays. Today's
// in-flight files are always kept, so sweeping never interferes with loggo's
// currently open file. Errors removing individual files are ignored (a locked
// file will simply be picked up on the next sweep).
func Sweep(dir string, retentionDays int) Result {
	var res Result
	if retentionDays <= 0 {
		retentionDays = DefaultRetentionDays
	}
	now := time.Now().In(time.Local)
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	cutoff := today.AddDate(0, 0, -(retentionDays - 1))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return res
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		date, ok := logDate(e.Name())
		if !ok || !date.Before(cutoff) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		if err := os.Remove(path); err != nil {
			continue
		}
		res.Removed++
		res.Bytes += info.Size()
	}
	return res
}
