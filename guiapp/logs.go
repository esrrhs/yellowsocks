package guiapp

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Log viewing. loggo writes one file per level per day
// (<prefix>_<LEVEL>_<date>.log), so "the log" is really four files that have to
// be merged to look like the single stream a user expects.
//
// The GUI reads the tail on demand instead of keeping a subscriber: the log is
// already on disk, and a file read cannot desynchronise from it or miss lines
// written while the view was closed.

const (
	guiLogPrefix = "yellowsocks-gui"
	// guiLogTailBytes bounds how much of each file is read per request. A line
	// is a few hundred bytes, so this covers well over the ~200 rows the view
	// asks for while keeping a 1s refresh cheap on a multi-megabyte file.
	guiLogTailBytes = 96 * 1024
)

// guiLogLevels is the merge order when the caller asks for everything. loggo
// only creates a file once something is written at that level, so missing
// files are normal and not an error.
var guiLogLevels = []string{"INFO", "WARN", "ERROR", "DEBUG"}

// GetLogs returns the most recent log lines, oldest first.
//
// level selects one loggo file ("INFO", "WARN", "ERROR", "DEBUG") or ""/"ALL"
// for the merged stream. At most limit lines are returned; a non-positive or
// oversized limit is clamped rather than rejected, because the view passes a
// user-selected size and a bad value should not blank the page.
func (a *App) GetLogs(level string, limit int) []string {
	if limit <= 0 || limit > 2000 {
		limit = 300
	}
	lv := strings.ToUpper(strings.TrimSpace(level))
	targets := []string{lv}
	if lv == "" || lv == "ALL" {
		targets = guiLogLevels
	}

	date := time.Now().Format("2006-01-02")
	var all []string
	for _, name := range targets {
		path := filepath.Join(DataDir(), guiLogPrefix+"_"+name+"_"+date+".log")
		lines, err := tailLines(path, guiLogTailBytes, limit)
		if err != nil {
			continue
		}
		all = append(all, lines...)
	}
	if len(targets) > 1 {
		// The prefix is an ISO-8601 timestamp, so lexicographic order is
		// chronological order and no parsing is needed.
		sort.SliceStable(all, func(i, j int) bool { return logTimeKey(all[i]) < logTimeKey(all[j]) })
		if len(all) > limit {
			all = all[len(all)-limit:]
		}
	}
	return all
}

// GetLogPath reports where the log files live, so the UI can point a user at
// them instead of describing the path in prose.
func (a *App) GetLogPath() string { return DataDir() }

type tailCacheKey struct {
	path     string
	maxBytes int64
	limit    int
}

type tailCacheEntry struct {
	size     int64
	modTime  time.Time
	complete []string // newest last; at most limit entries
	partial  string   // trailing line without a newline
}

var (
	tailCacheMu sync.Mutex
	tailCache   = map[tailCacheKey]*tailCacheEntry{}
)

func keepLastLines(lines []string, limit int) []string {
	if limit <= 0 || len(lines) <= limit {
		return lines
	}
	return lines[len(lines)-limit:]
}

func trimTrailingBlank(lines []string) []string {
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// tailLines reads the last maxBytes of path and returns up to limit complete
// lines from it. Consecutive calls reuse a cache of already-read lines and only
// read the bytes appended since the previous call, so the cost stays flat as
// the file grows. The returned lines are identical to a fresh tail read.
func tailLines(path string, maxBytes int64, limit int) ([]string, error) {
	tailCacheMu.Lock()
	defer tailCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	key := tailCacheKey{path: path, maxBytes: maxBytes, limit: limit}
	e := tailCache[key]
	if e == nil || st.Size() < e.size || !st.ModTime().Equal(e.modTime) {
		e = &tailCacheEntry{}
		start := int64(0)
		if st.Size() > maxBytes {
			start = st.Size() - maxBytes
		}
		buf := make([]byte, st.Size()-start)
		if len(buf) > 0 {
			if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
				return nil, err
			}
			lines := strings.Split(string(buf), "\n")
			// When the read started mid-file the first element is partial.
			if start > 0 && len(lines) > 1 {
				lines = lines[1:]
			}
			lines = trimTrailingBlank(lines)
			if !strings.HasSuffix(string(buf), "\n") && len(lines) > 0 {
				e.partial = lines[len(lines)-1]
				lines = lines[:len(lines)-1]
			}
			e.complete = keepLastLines(lines, limit)
		}
		e.size = st.Size()
		e.modTime = st.ModTime()
		tailCache[key] = e
	} else if st.Size() > e.size {
		buf := make([]byte, st.Size()-e.size)
		if _, err := f.ReadAt(buf, e.size); err != nil && err != io.EOF {
			return nil, err
		}
		text := e.partial + string(buf)
		e.partial = ""
		lines := strings.Split(text, "\n")
		if !strings.HasSuffix(string(buf), "\n") && len(lines) > 0 {
			e.partial = lines[len(lines)-1]
			lines = lines[:len(lines)-1]
		}
		lines = trimTrailingBlank(lines)
		e.complete = keepLastLines(append(e.complete, lines...), limit)
		e.size = st.Size()
		e.modTime = st.ModTime()
	}

	out := make([]string, 0, len(e.complete)+1)
	out = append(out, e.complete...)
	if e.partial != "" {
		out = append(out, e.partial)
	}
	return out, nil
}

// logTimeKey extracts the bracketed timestamp from a loggo line, e.g.
// "[INFO] [2026-11-25T21:43:08.8090209+08:00] [file.go:12] ...".
func logTimeKey(line string) string {
	first := strings.Index(line, "[")
	if first < 0 {
		return ""
	}
	second := strings.Index(line[first+1:], "[")
	if second < 0 {
		return ""
	}
	rest := line[first+1+second+1:]
	end := strings.Index(rest, "]")
	if end <= 0 {
		return ""
	}
	return rest[:end]
}
