//go:build windows

package guiapp

import (
	"syscall"

	"github.com/esrrhs/gohome/loggo"
)

var (
	procGetPriorityClass = syscall.NewLazyDLL("kernel32.dll").NewProc("GetPriorityClass")
	procSetPriorityClass = syscall.NewLazyDLL("kernel32.dll").NewProc("SetPriorityClass")
)

const (
	priorityClassIdle        = 0x00000040
	priorityClassBelowNormal = 0x00004000
	priorityClassNormal      = 0x00000020
)

// EnsureNormalPriority raises a copy launched at below-normal priority back to
// normal. Task Scheduler's default task priority (7) maps to
// BELOW_NORMAL_PRIORITY_CLASS; on a CPU-saturated machine such a process --
// together with the WebView2 children it spawns, which inherit the class --
// only runs when no normal-priority thread is ready, so the window took
// seconds to hide or show and the 4s tray probes timed out while the app was
// healthy. Only idle/below-normal launches are raised; an above-normal launch
// is left alone.
func EnsureNormalPriority() {
	h, _ := syscall.GetCurrentProcess()
	cur, _, _ := procGetPriorityClass.Call(uintptr(h))
	if cur != priorityClassIdle && cur != priorityClassBelowNormal {
		return
	}
	if r1, _, _ := procSetPriorityClass.Call(uintptr(h), priorityClassNormal); r1 != 0 {
		loggo.Info("[GUI] process priority raised from %#x to normal", uint32(cur))
	}
}
