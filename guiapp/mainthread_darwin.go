//go:build darwin

package guiapp

/*
#include <stdint.h>
#include <stdlib.h>

void ysDispatchToMain(void *ctx);
void ysSetAccessoryPolicy(void);
void ysActivateIgnoringOtherApps(void);
*/
import "C"

import (
	"sync"
	"unsafe"

	"github.com/esrrhs/gohome/loggo"
)

// AppKit operations must run on the main thread, and Wails already owns that
// run loop. runOnMainThread queues fn onto the main queue; used by the tray,
// whose library otherwise wants to start its own NSApp loop.
var (
	mainThreadMu  sync.Mutex
	mainThreadFns = make(map[uintptr]func())
	mainThreadSeq uintptr
)

func runOnMainThread(fn func()) {
	mainThreadMu.Lock()
	mainThreadSeq++
	id := mainThreadSeq
	mainThreadFns[id] = fn
	mainThreadMu.Unlock()

	// The context is C memory, not a Go pointer: dispatch only carries it
	// through until the callback runs on the main thread.
	ctx := C.malloc(C.size_t(unsafe.Sizeof(C.uintptr_t(0))))
	if ctx == nil {
		loggo.Error("[GUI] main thread dispatch: malloc failed")
		return
	}
	*(*C.uintptr_t)(ctx) = C.uintptr_t(id)
	C.ysDispatchToMain(ctx)
}

//export ysMainThreadCallback
func ysMainThreadCallback(ctx unsafe.Pointer) {
	id := uintptr(*(*C.uintptr_t)(ctx))
	C.free(ctx)
	mainThreadMu.Lock()
	fn := mainThreadFns[id]
	delete(mainThreadFns, id)
	mainThreadMu.Unlock()
	if fn != nil {
		fn()
	}
}

// configureDock makes the app a menu-bar-only accessory: it disappears from
// the Dock (and from Cmd-Tab) while keeping windows and the status item.
func configureDock() {
	runOnMainThread(func() { C.ysSetAccessoryPolicy() })
}

// activateWindowApp brings an accessory app to the front; a plain WindowShow
// is not enough because accessory apps are never activated automatically.
func activateWindowApp() {
	runOnMainThread(func() { C.ysActivateIgnoringOtherApps() })
}
