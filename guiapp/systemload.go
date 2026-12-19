package guiapp

// systemBusyThreshold is the whole-machine CPU utilisation above which the app
// treats a missing probe or a slow bring-up as environmental slowness rather
// than as evidence that its own threads are wedged. A saturated machine makes
// 2s message probes, WebView heartbeats and PowerShell/WMI setup calls miss
// their budgets even though nothing in the app is deadlocked; restarting the
// app (or tearing a half-built TUN down and retrying in a tight loop) only
// adds load and makes the outage worse.
const systemBusyThreshold = 0.85

// busyFromSystemTimes computes CPU utilisation from two GetSystemTimes
// samples. The kernel time total includes idle time on Windows, so
// utilisation = 1 - idleDelta / (kernelDelta + userDelta).
func busyFromSystemTimes(prevIdle, prevKernel, prevUser, idle, kernel, user uint64) (float64, bool) {
	if kernel < prevKernel || user < prevUser || idle < prevIdle {
		return 0, false
	}
	total := (kernel - prevKernel) + (user - prevUser)
	if total == 0 {
		return 0, false
	}
	idleDelta := idle - prevIdle
	if idleDelta >= total {
		return 0, true
	}
	return float64(total-idleDelta) / float64(total), true
}
