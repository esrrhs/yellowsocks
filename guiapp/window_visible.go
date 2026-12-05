package guiapp

import (
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// windowVisibilityLoop pushes the real Win32 window visibility to the
// frontend. WebView2 keeps document.visibilityState "visible" when Wails
// hides the window with ShowWindow(SW_HIDE), so the UI cannot tell that it is
// sitting in the tray and would keep polling (and rendering) at full rate.
//
// The event is emitted once a second rather than only on a change: Wails
// events are not replayed, so a renderer that registers its listener a moment
// late still converges on the correct state. The frontend ignores repeats,
// and the runtime call is guarded exactly like the other event plumbing so
// the non-Wails test driver is unaffected.
func (a *App) windowVisibilityLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-a.shutdownDone:
			return
		case <-ticker.C:
			// frontendEvents is flipped by the GUI shell after startup, so
			// read it under the same lock the writer uses.
			a.mu.Lock()
			enabled, ctx := a.frontendEvents, a.ctx
			a.mu.Unlock()
			if !enabled || ctx == nil {
				continue
			}
			runtime.EventsEmit(ctx, "window:visibility", windowIsVisible())
		}
	}
}
