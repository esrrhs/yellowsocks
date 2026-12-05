package proxy

import (
	"fmt"
	"sync"
	"time"
)

// A broken upstream makes every new connection fail in the same way. Writing
// one ERROR line per connection fills the log with megabytes of identical
// text and costs real formatting/IO time on the hot path. Collapse identical
// failures into one line per window and report how many were suppressed.
//
// Only the log line is gated. The failure is still recorded on the session and
// reported to the node manager, so routing decisions, counters and node
// health are exactly as before.
const upstreamErrWindow = 5 * time.Second

var (
	upstreamErrMu   sync.Mutex
	upstreamErrSeen = map[string]*upstreamErrBurst{}
)

type upstreamErrBurst struct {
	last time.Time
	n    int
}

// upstreamErrGate returns -1 when this failure should not be logged yet,
// otherwise the number of similar failures suppressed since the last line.
// The first failure for a key is always logged immediately.
func upstreamErrGate(key string) int {
	now := time.Now()
	upstreamErrMu.Lock()
	defer upstreamErrMu.Unlock()
	b := upstreamErrSeen[key]
	if b == nil {
		upstreamErrSeen[key] = &upstreamErrBurst{last: now}
		return 0
	}
	b.n++
	if now.Sub(b.last) < upstreamErrWindow {
		return -1
	}
	suppressed := b.n - 1
	b.n = 0
	b.last = now
	return suppressed
}

// gateSuffix renders the suppressed count for a gated error line. Keeping it
// as a string argument means loggo.Error stays at the original call site, so
// the file/line and function in the log still point to the failing path.
func gateSuffix(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%d similar failures suppressed in the last %s)", n, upstreamErrWindow)
}
