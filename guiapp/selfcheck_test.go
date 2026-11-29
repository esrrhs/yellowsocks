package guiapp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The restart budget is the thing that stops a wedged installation from
// becoming a boot loop: N attempts inside the window, then hands off, and the
// window slides so a later day gets its budget back.
func TestSelfRestartBudget(t *testing.T) {
	path := filepath.Join(DataDir(), "selfcheck-restarts.log")
	_ = os.Remove(path)
	defer os.Remove(path)

	now := time.Unix(1795900000, 0)
	for i := 0; i < selfRestartMaxCount; i++ {
		if !allowSelfRestart(now.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("attempt %d/%d refused", i+1, selfRestartMaxCount)
		}
	}
	if allowSelfRestart(now.Add(time.Minute)) {
		t.Fatalf("attempt beyond the budget (more than %d in %s) was allowed", selfRestartMaxCount, selfRestartWindow)
	}
	if !allowSelfRestart(now.Add(selfRestartWindow + time.Minute)) {
		t.Fatal("attempt after the window slid was refused")
	}
}
