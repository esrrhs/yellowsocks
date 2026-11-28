//go:build darwin

package guiapp

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/esrrhs/gohome/loggo"
)

// The TUN copy runs as root but keeps using the user's data directory. Files
// it creates there (settings, logs, the instance socket) would otherwise be
// root-owned and the next unelevated launch could neither append to its log
// nor rewrite settings. Remember the directory's owner before the first write
// and hand everything back on exit.
var (
	dataOwnerOnce sync.Once
	dataOwnerUID  = -1
	dataOwnerGID  = -1
)

func recordDataDirOwner() {
	if !isElevated() {
		return
	}
	dataOwnerOnce.Do(func() {
		st, err := os.Stat(DataDir())
		if err != nil {
			return
		}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			dataOwnerUID = int(sys.Uid)
			dataOwnerGID = int(sys.Gid)
		}
	})
}

// restoreDataDirOwnership chowns everything written under the data directory
// back to its original owner.
func restoreDataDirOwnership() {
	if dataOwnerUID < 0 {
		return
	}
	entries, err := os.ReadDir(DataDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		path := filepath.Join(DataDir(), e.Name())
		if err := os.Chown(path, dataOwnerUID, dataOwnerGID); err != nil {
			loggo.Warn("[GUI] hand %s back to the user: %v", e.Name(), err)
		}
	}
}
