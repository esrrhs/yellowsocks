//go:build windows

package guiapp

import (
	"os"
	"syscall"
)

var (
	procTerminateProcess = syscall.NewLazyDLL("kernel32.dll").NewProc("TerminateProcess")
	procCurrentProcess   = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentProcess")
)

// forceExitProcess terminates the process without running DLL detach
// handlers. ExitProcess (and therefore os.Exit) calls DllMain(DETACH) for
// every loaded DLL first, and WebView2's can stall for the better part of a
// minute — the old copy of the app then lives on, holding the instance claim
// its replacement is waiting for. TerminateProcess skips that teardown; by
// the time this is called all of our own state is already down.
func forceExitProcess(code uint32) {
	h, _, _ := procCurrentProcess.Call()
	procTerminateProcess.Call(h, uintptr(code))
	os.Exit(int(code)) // only reached if TerminateProcess itself failed
}
