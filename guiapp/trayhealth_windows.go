//go:build windows

package guiapp

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/esrrhs/gohome/loggo"
	"golang.org/x/sys/windows"
)

var (
	procEnumWindows    = moduser32.NewProc("EnumWindows")
	procGetWindowPID   = moduser32.NewProc("GetWindowThreadProcessId")
	procGetClassNameW  = moduser32.NewProc("GetClassNameW")
	procIsWindow       = moduser32.NewProc("IsWindow")
	procSendMsgTimeout = moduser32.NewProc("SendMessageTimeoutW")
	procLoadImage      = moduser32.NewProc("LoadImageW")
	procShellNotify    = modshell32.NewProc("Shell_NotifyIconW")
	procNotifyIconRect = modshell32.NewProc("Shell_NotifyIconGetRect")
	procGetGUIThread   = moduser32.NewProc("GetGUIThreadInfo")
)

const (
	systrayWindowClass = "SystrayClass"
	wmNull             = 0
	smtoAbortIfHung    = 2
	trayPingTimeoutMS  = 2000
)

// Re-adding a dropped icon reuses the library's registration slot: same
// window, same id, same callback message, so clicks keep reaching its window
// procedure.
const (
	trayIconID = 100
	wmSystray  = 0x0401 // WM_USER+1
	nimAdd     = 0
	nifMessage = 0x1
	nifIcon    = 0x2
	nifTip     = 0x4
)

// trayIconData mirrors NOTIFYICONDATAW with the same layout the systray
// library uses, so a re-added icon lands on the slot its window procedure
// already handles.
type trayIconData struct {
	Size            uint32
	Wnd             uintptr
	ID, Flags       uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State, StateMask uint32
	Info            [256]uint16
	Timeout, Version uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GuidItem        [16]byte
	BalloonIcon     uintptr
}

type trayIconIdentifier struct {
	cbSize   uint32
	hWnd     uintptr
	uID      uint32
	guidItem [16]byte
}

// watchTrayLoop proves, every few seconds, that the tray window's message loop
// still answers. The failure it watches for is silent: the icon itself is
// drawn by Explorer, so it stays on screen even when the thread that owns it
// stops pumping messages — clicks and the menu then go nowhere while the rest
// of the app looks perfectly healthy. A goroutine dump taken at that moment
// names whatever the tray thread is stuck on; without it the hang is a
// mystery that repeats itself.
func watchTrayLoop(stop <-chan struct{}) {
	const probeInterval = 5 * time.Second
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	var (
		hwnd      uintptr
		hungSince time.Time // first failed probe of the current episode
		warned    bool      // the episode lasted long enough to log
		dumped    bool
		iconLost  bool // re-add failed at least once; log the failure once
	)
	prev := time.Now()
	for {
		var now time.Time
		select {
		case <-stop:
			return
		case now = <-ticker.C:
		}
		// A suspend or a machine-wide stall delays this very tick; that gap
		// says nothing about the tray, so the episode is reset instead of
		// counting it as silence.
		if now.Sub(prev) > 3*probeInterval {
			prev = now
			hungSince, warned, dumped = time.Time{}, false, false
			continue
		}
		prev = now
		if hwnd == 0 || !isWindow(hwnd) {
			hwnd = findTrayWindow()
		}
		if hwnd == 0 {
			continue
		}
		// The shell can lose the icon without the window noticing: at logon
		// the registration may happen before Explorer owns the taskbar, and
		// nothing in the library retries after a failed first add. Ask the
		// shell whether the slot still exists and put it back when it does
		// not.
		if registered, checkable := trayIconRegistered(hwnd); checkable && !registered {
			if reAddTrayIcon(hwnd) {
				loggo.Info("[GUI] tray watchdog: the shell had lost the icon; re-added it")
				iconLost = false
			} else if !iconLost {
				loggo.Warn("[GUI] tray watchdog: tray icon is not registered and re-adding failed; retrying every probe")
				iconLost = true
			}
		} else {
			iconLost = false
		}
		if trayResponds(hwnd) {
			if warned {
				loggo.Warn("[GUI] tray watchdog: message loop answers again after %s", time.Since(hungSince).Round(time.Second))
			}
			hungSince, warned, dumped = time.Time{}, false, false
			continue
		}
		if hungSince.IsZero() {
			// One missed probe happens under load (a busy shell, icon churn);
			// only a miss that repeats is the failure worth reporting.
			hungSince = time.Now()
			continue
		}
		if !warned && time.Since(hungSince) >= 5*time.Second {
			warned = true
			loggo.Warn("[GUI] tray watchdog: tray window stopped answering %s ago; clicks and the menu are dead until this clears",
				time.Since(hungSince).Round(time.Second))
		}
		if !dumped && time.Since(hungSince) >= 10*time.Second {
			dumped = true
			if path := dumpTrayHangStacks(); path != "" {
				loggo.Warn("[GUI] tray watchdog: still silent after %s; goroutine stacks written to %s",
					time.Since(hungSince).Round(time.Second), path)
			}
		}
	}
}

// findTrayWindow locates the hidden window energye/systray creates for this
// process. The class name is generic — other apps built on the same systray
// fork use it too — so the process id decides which window is ours; with the
// single-instance mutex held there is at most one.
//
// The enumeration callback is registered once: syscall.NewCallback has a hard
// per-process cap, and the watchdog may probe for hours.
var (
	trayEnumOnce  sync.Once
	trayEnumProc  uintptr
	trayEnumFound uintptr
	trayEnumSelf  = windows.GetCurrentProcessId()
	// trayEnumMu guards the result slot: the watchdog, the self-check and the
	// refresh ticker may look for the window concurrently.
	trayEnumMu sync.Mutex
)

func findTrayWindow() uintptr {
	trayEnumMu.Lock()
	defer trayEnumMu.Unlock()
	trayEnumOnce.Do(func() {
		trayEnumProc = syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
			var pid uint32
			procGetWindowPID.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid != trayEnumSelf {
				return 1 // continue enumeration
			}
			var buf [64]uint16
			n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			if n == 0 || windows.UTF16ToString(buf[:n]) != systrayWindowClass {
				return 1
			}
			trayEnumFound = hwnd
			return 0 // stop enumeration
		})
	})
	trayEnumFound = 0
	procEnumWindows.Call(trayEnumProc, 0)
	return trayEnumFound
}

// trayResponds sends WM_NULL and waits for the owning thread to pick it up.
// A thread that is pumping messages answers within microseconds; a blocked
// one answers never, which is exactly the failure being watched for -- except
// while a menu is tracked: a thread in menu mode postpones sent messages by
// design, so an open tray menu must read as alive, not as a dead loop.
func trayResponds(hwnd uintptr) bool {
	if windowInMenuMode(hwnd) {
		return true
	}
	var res uintptr
	r1, _, _ := procSendMsgTimeout.Call(hwnd, wmNull, 0, 0, smtoAbortIfHung, trayPingTimeoutMS, uintptr(unsafe.Pointer(&res)))
	return r1 != 0
}

// trayMenuOpen reports whether the tray thread is running a menu right now.
func trayMenuOpen() bool {
	hwnd := findTrayWindow()
	return hwnd != 0 && windowInMenuMode(hwnd)
}

// guiThreadInfo mirrors GUITHREADINFO; only the fields the menu check reads
// are spelled out.
type guiThreadInfo struct {
	Size      uint32
	Flags     uint32
	Active    uintptr
	Focus     uintptr
	Capture   uintptr
	MenuOwner uintptr
	MoveSize  uintptr
	Caret     uintptr
	CaretRect [4]int32
}

// The discrete flag most builds set while a menu loop runs. GUI_INMENUMODE is
// documented as unsupported, hwndMenuOwner covers what the flags miss.
const (
	guiSystemMenuMode = 0x00000008
	guiPopupMenuMode  = 0x00000010
)

// windowInMenuMode reports whether the thread owning hwnd is inside a menu
// loop. Two expensive things follow a menu being open, and both once read as
// a hang: sent messages are postponed until the menu closes, and menu edits
// from other goroutines block on it. On 2026-12-01 the self-check took a tray
// menu the user had open for a dead tray loop and restarted the app.
func windowInMenuMode(hwnd uintptr) bool {
	tid, _, _ := procGetWindowPID.Call(hwnd, 0)
	if tid == 0 {
		return false
	}
	var gti guiThreadInfo
	gti.Size = uint32(unsafe.Sizeof(gti))
	if r1, _, _ := procGetGUIThread.Call(tid, uintptr(unsafe.Pointer(&gti))); r1 == 0 {
		return false
	}
	return gti.MenuOwner != 0 || gti.Flags&(guiSystemMenuMode|guiPopupMenuMode) != 0
}

func isWindow(hwnd uintptr) bool {
	r1, _, _ := procIsWindow.Call(hwnd)
	return r1 != 0
}

// trayIconRegistered asks the shell whether the icon slot still exists.
// Shell_NotifyIconGetRect answers with the slot's screen rect (present) or
// E_NOTFOUND (gone); a shell too old to export it reports "cannot check", in
// which case the watchdog only pings.
func trayIconRegistered(hwnd uintptr) (registered, checkable bool) {
	if err := procNotifyIconRect.Find(); err != nil {
		return true, false
	}
	id := trayIconIdentifier{
		cbSize: uint32(unsafe.Sizeof(trayIconIdentifier{})),
		hWnd:   hwnd,
		uID:    trayIconID,
	}
	var rect [4]int32
	hr, _, _ := procNotifyIconRect.Call(uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&rect[0])))
	return int32(hr) == 0, true
}

var (
	trayHICON     uintptr
	trayHICONOnce sync.Once
)

// trayIconHandle loads the app icon once for the re-add path. The same bytes
// travel through the same temp-file-and-LoadImage route the systray library
// uses for its own first registration.
func trayIconHandle() uintptr {
	trayHICONOnce.Do(func() {
		path := filepath.Join(os.TempDir(), "yellowsocks-tray.ico")
		if err := os.WriteFile(path, icoFromPNG(appIconPNG), 0o644); err != nil {
			loggo.Warn("[GUI] tray watchdog: writing the icon for re-add: %v", err)
			return
		}
		p, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			return
		}
		const (
			imageIcon      = 1
			lrLoadFromFile = 0x10
			lrDefaultSize  = 0x40
		)
		res, _, _ := procLoadImage.Call(0, uintptr(unsafe.Pointer(p)), imageIcon, 0, 0, lrLoadFromFile|lrDefaultSize)
		trayHICON = res
	})
	return trayHICON
}

// reAddTrayIcon registers the icon again on the slot the library's window
// procedure already listens to.
func reAddTrayIcon(hwnd uintptr) bool {
	h := trayIconHandle()
	if h == 0 {
		return false
	}
	nid := trayIconData{
		Size:            uint32(unsafe.Sizeof(trayIconData{})),
		Wnd:             hwnd,
		ID:              trayIconID,
		Flags:           nifMessage | nifIcon | nifTip,
		CallbackMessage: wmSystray,
		Icon:            h,
	}
	tip, err := syscall.UTF16FromString("YellowSocks")
	if err == nil {
		copy(nid.Tip[:], tip)
	}
	res, _, _ := procShellNotify.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	return res != 0
}

// dumpTrayHangStacks writes every goroutine stack to a file next to the data
// files. The dump is kept whole — the tray thread's own stack is the headline,
// but the goroutine it is waiting on (or the one holding a lock it needs) is
// just as likely to be the answer, and filtering here would hide it.
func dumpTrayHangStacks() string {
	var buf []byte
	for size := 1 << 20; size <= 16<<20; size *= 2 {
		buf = make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			buf = buf[:n]
			break
		}
	}
	path := filepath.Join(DataDir(), "tray-hang-"+time.Now().Format("20060102-150405")+".log")
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		loggo.Warn("[GUI] tray watchdog: writing stack dump: %v", err)
		return ""
	}
	return path
}
