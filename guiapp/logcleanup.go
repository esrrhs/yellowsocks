package guiapp

import (
	"fmt"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/core/logclean"
)

// logCleanupInterval is how often the GUI sweeps expired log files in addition
// to the sweep on startup. Daily loggo files and tray-hang dumps are the only
// files eligible; config, stats and binaries are never touched.
const logCleanupInterval = 6 * time.Hour

func (a *App) logCleanupLoop() {
	sweepExpiredLogs()
	ticker := time.NewTicker(logCleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.shutdownDone:
			return
		case <-ticker.C:
			sweepExpiredLogs()
		}
	}
}

func sweepExpiredLogs() logclean.Result {
	days := logclean.DefaultRetentionDays
	if st, err := loadSettings(); err == nil && st.LogRetentionDays > 0 {
		days = st.LogRetentionDays
	}
	res := logclean.Sweep(DataDir(), days)
	if res.Removed > 0 {
		loggo.Info("[GUI] removed %d expired log files (%d bytes, retention %d days)", res.Removed, res.Bytes, days)
	}
	return res
}

// CleanExpiredLogs triggers a log sweep on demand and returns a short summary.
// Bound to the frontend so the log view can offer a manual cleanup button.
func (a *App) CleanExpiredLogs() string {
	res := sweepExpiredLogs()
	return fmt.Sprintf("Removed %d expired log files (%.2f MB)", res.Removed, float64(res.Bytes)/(1024*1024))
}
