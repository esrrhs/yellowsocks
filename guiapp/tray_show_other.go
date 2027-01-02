//go:build !windows

package guiapp

import (
	"context"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// showMainWindowSteps raises the window through the Wails runtime. macOS is an
// accessory app, so WindowShow alone does not activate it and activateWindowApp
// brings it to the front.
func showMainWindowSteps(ctx context.Context) {
	timedTrayStep("unminimise", func() { wailsruntime.WindowUnminimise(ctx) })
	timedTrayStep("show", func() { wailsruntime.WindowShow(ctx) })
	timedTrayStep("topmost", func() {
		wailsruntime.WindowSetAlwaysOnTop(ctx, true)
		wailsruntime.WindowSetAlwaysOnTop(ctx, false)
	})
	timedTrayStep("activate", activateWindowApp)
}
