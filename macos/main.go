package main

import (
	"embed"
	"os"
	"runtime/debug"
	"time"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/guiapp"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend/dist
var assets embed.FS

// macOS shell for the YellowSocks GUI. All shared logic (engine bindings,
// tray, system proxy, TUN, embedded frontend assets) lives in guiapp; this
// file only wires the Wails app for macOS. Build with `wails build` in this
// directory.
func main() {
	// Soft memory cap: keeps normal throughput at default GOGC=100 while
	// releasing burst heap back to the OS as memory approaches the limit.
	debug.SetMemoryLimit(128 << 20)

	logWritable, startHidden := true, false
	if !runningBindingsGeneration {
		// The app bundle directory is read-only for signed installs, so the
		// data directory falls back to the per-user location. loggo writes into
		// the CWD and panics when it cannot, so this must run before logging.
		logWritable, startHidden = guiapp.Boot()
		loggo.Ini(loggo.Config{
			Level:     loggo.NameToLevel("info"),
			Prefix:    "yellowsocks-gui",
			NoLogFile: !logWritable,
		})

		// A previous instance may have been hard-killed while the system proxy
		// was registered; clear that stale registration so traffic is not sent
		// to a dead port.
		guiapp.CleanupStaleSystemProxy()
		loggo.Info("[GUI] start: euid=%d uid=%d data=%s", os.Geteuid(), os.Getuid(), guiapp.DataDir())

		// The TUN-mode authorized relaunch hands over to this copy: give the
		// old instance a moment to release its listen ports, then confirm we
		// are alive so it can quit.
		if guiapp.ElevatedRequested() && !guiapp.ElevatedDirect() {
			time.Sleep(2 * time.Second)
			guiapp.WriteElevatedHandshake()
		}

		// Only one copy may run: a second one cannot bind the engine ports and
		// would tear down routes the live copy relies on. The handover
		// successor needs to outlast the predecessor's TUN teardown.
		instanceWait := time.Second
		if (guiapp.ElevatedRequested() && !guiapp.ElevatedDirect()) || guiapp.Restarted() {
			instanceWait = 60 * time.Second
		}
		if !guiapp.AcquireSingleInstance(instanceWait) {
			return
		}
	}

	app := guiapp.NewApp()
	app.EnableFrontendEvents()
	app.SetStartHidden(startHidden)

	err := wails.Run(&options.App{
		Title:       "YellowSocks",
		Width:       1024,
		Height:      720,
		MinWidth:    800,
		MinHeight:   600,
		StartHidden: startHidden,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 24, G: 26, B: 32, A: 1},
		OnStartup:        app.Startup,
		OnBeforeClose:    app.BeforeClose,
		OnShutdown:       app.Shutdown,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		loggo.Error("fatal: %s", err.Error())
	}
}
