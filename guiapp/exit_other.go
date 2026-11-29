//go:build !windows

package guiapp

import "os"

func forceExitProcess(code uint32) { os.Exit(int(code)) }
