package main

import (
	"flag"
	"os"

	"github.com/esrrhs/gohome/loggo"
	"github.com/esrrhs/yellowsocks/guiapp"
)

// yellowsocks-tun-helper is the privileged half of macOS TUN mode. It is
// installed once (a single authorization) into /Library/PrivilegedHelperTools
// and started by launchd at boot; the GUI then controls it over a Unix socket.
// No password prompt is needed for later toggles.
func main() {
	dataDir := flag.String("data-dir", "", "directory holding the config, logs and DNS journal")
	socket := flag.String("socket", "/var/run/yellowsocks-tun.sock", "control socket path")
	flag.Parse()

	if *dataDir != "" {
		if err := os.MkdirAll(*dataDir, 0o755); err == nil {
			_ = os.Chdir(*dataDir)
		}
	}
	loggo.Ini(loggo.Config{
		Level:  loggo.NameToLevel("info"),
		Prefix: "yellowsocks-tun-helper",
	})
	if err := guiapp.RunTunHelper(*socket); err != nil {
		loggo.Error("helper stopped: %v", err)
		os.Exit(1)
	}
}
