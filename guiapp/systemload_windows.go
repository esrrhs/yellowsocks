//go:build windows

package guiapp

import (
	"sync"
	"time"
	"unsafe"
)

// systemBusy reports whether the machine as a whole is under heavy CPU load
// (>= systemBusyThreshold), using two GetSystemTimes samples. It is cheap
// enough to call from the health loop, the TUN watchdog and the retry
// scheduler; results are cached for two seconds so concurrent callers share
// one measurement. A stale or absent sample takes a short fresh delta instead
// of trusting counters from minutes ago.
var (
	procGetSystemTimes = modkernel32.NewProc("GetSystemTimes")
	sysLoadMu          sync.Mutex
	sysLoadPrevAt      time.Time
	sysLoadPrevIdle    uint64
	sysLoadPrevKernel  uint64
	sysLoadPrevUser    uint64
	sysLoadLastAt      time.Time
	sysLoadLastBusy    bool
)

type systemFiletime struct {
	Low  uint32
	High uint32
}

func (f systemFiletime) uint64() uint64 { return uint64(f.High)<<32 | uint64(f.Low) }

func readSystemTimes() (idle, kernel, user uint64, ok bool) {
	var i, k, u systemFiletime
	r1, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&i)),
		uintptr(unsafe.Pointer(&k)),
		uintptr(unsafe.Pointer(&u)),
	)
	if r1 == 0 {
		return 0, 0, 0, false
	}
	return i.uint64(), k.uint64(), u.uint64(), true
}

func systemBusy() bool {
	sysLoadMu.Lock()
	defer sysLoadMu.Unlock()
	now := time.Now()
	if !sysLoadLastAt.IsZero() && now.Sub(sysLoadLastAt) < 2*time.Second {
		return sysLoadLastBusy
	}
	idle, kernel, user, ok := readSystemTimes()
	if !ok {
		sysLoadLastAt, sysLoadLastBusy = now, false
		return false
	}
	var busy bool
	if !sysLoadPrevAt.IsZero() && now.Sub(sysLoadPrevAt) <= 15*time.Second {
		if util, valid := busyFromSystemTimes(sysLoadPrevIdle, sysLoadPrevKernel, sysLoadPrevUser, idle, kernel, user); valid {
			busy = util >= systemBusyThreshold
		}
	} else {
		// No recent baseline: take a short fresh delta so a caller that has
		// not run for a while still gets an answer.
		time.Sleep(120 * time.Millisecond)
		if idle2, kernel2, user2, ok2 := readSystemTimes(); ok2 {
			if util, valid := busyFromSystemTimes(idle, kernel, user, idle2, kernel2, user2); valid {
				busy = util >= systemBusyThreshold
			}
		}
	}
	sysLoadPrevAt, sysLoadPrevIdle, sysLoadPrevKernel, sysLoadPrevUser = now, idle, kernel, user
	sysLoadLastAt, sysLoadLastBusy = now, busy
	return busy
}
