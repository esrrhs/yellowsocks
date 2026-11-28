//go:build darwin

package guiapp

import (
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"golang.org/x/sys/unix"
)

// One process at a time on macOS: an exclusive flock on a file in the data
// directory. The kernel drops the lock when the process dies (crash included),
// so a stale file can never block the next launch.
//
// The "bring the existing window forward" handshake is a UNIX socket in the
// same directory: a second double-click connects, writes "show" and exits
// while the owner raises its window. Without this a logon start (no window)
// would make a desktop double-click look like nothing happened.
const (
	instanceLockName = "instance.lock"
	instanceSockName = "instance.sock"
)

var (
	instanceLockFile *os.File
	instanceListener net.Listener
)

func instanceLockPath() string { return filepath.Join(DataDir(), instanceLockName) }
func instanceSockPath() string { return filepath.Join(DataDir(), instanceSockName) }

// AcquireSingleInstance claims the lock, waiting up to timeout so a TUN
// handover successor can outlive its predecessor's teardown. Returns false
// when another instance still owns it, after asking that instance to show its
// window.
func AcquireSingleInstance(timeout time.Duration) bool {
	path := instanceLockPath()
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err == nil {
			if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
				instanceLockFile = f
				return true
			}
			_ = f.Close()
		}
		if time.Now().After(deadline) {
			requestShowExisting()
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// requestShowExisting asks the running instance to surface its window. Best
// effort: the socket may not be up yet, or the owner may be shutting down.
func requestShowExisting() {
	conn, err := net.DialTimeout("unix", instanceSockPath(), time.Second)
	if err != nil {
		return
	}
	_, _ = conn.Write([]byte("show\n"))
	_ = conn.Close()
}

// WatchShowRequests serves the show handshake for the life of the app.
func WatchShowRequests(show func()) {
	path := instanceSockPath()
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		loggo.Warn("[GUI] cannot listen for show requests: %v", err)
		return
	}
	instanceListener = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 16)
			n, _ := conn.Read(buf)
			_ = conn.Close()
			if n > 0 {
				go show()
			}
		}
	}()
}

// ReleaseSingleInstance drops the lock and the socket so a waiting successor
// (the elevated TUN copy) can take over.
func ReleaseSingleInstance() {
	if instanceListener != nil {
		_ = instanceListener.Close()
		instanceListener = nil
		_ = os.Remove(instanceSockPath())
	}
	if instanceLockFile != nil {
		_ = unix.Flock(int(instanceLockFile.Fd()), unix.LOCK_UN)
		_ = instanceLockFile.Close()
		instanceLockFile = nil
	}
}
