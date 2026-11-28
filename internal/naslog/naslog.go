// Package naslog keeps logs and request statistics as files on the shared
// data root instead of the database:
//
//	<root>/logs/<category>/<instance>/<YYYY-MM-DD>.jsonl
//
// Each instance start writes its own directory (no two writers share a file),
// one append-only JSON Lines file per UTC day. Files are never rewritten or
// renamed, so other instances can read them at any time. The leader removes
// files older than each category's retention.
package naslog

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Categories and their retention.
const (
	Service       = "service"        // run logs (stdout JSON, except access lines)
	Access        = "access"         // one line per request
	Metrics       = "metrics"        // one line per closed minute and instance
	MetricsHourly = "metrics-hourly" // cluster-wide hourly sums written by the leader
)

var Retention = map[string]time.Duration{
	Service:       30 * 24 * time.Hour,
	Access:        14 * 24 * time.Hour,
	Metrics:       3 * 24 * time.Hour,
	MetricsHourly: 90 * 24 * time.Hour,
}

// Dir is the directory of a category.
func Dir(root, category string) string { return filepath.Join(root, "logs", category) }

// InstanceDir names one instance start: "/" in member IDs is not allowed in
// a path element.
func InstanceDir(instance string) string {
	return strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(instance)
}

// Day is the file name of a UTC day.
func Day(t time.Time) string { return t.UTC().Format("2006-01-02") + ".jsonl" }

// Writer appends lines asynchronously; a full buffer drops lines (counted)
// rather than slowing the service.
type Writer struct {
	dir     string
	lines   chan []byte
	dropped atomic.Uint64
	done    chan struct{}
	once    sync.Once
	// closeMu orders Write against Close: a write after Close is dropped
	// instead of sending on the closed channel.
	closeMu sync.RWMutex
	closed  bool
}

func NewWriter(root, category, instance string) (*Writer, error) {
	dir := filepath.Join(Dir(root, category), InstanceDir(instance))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	w := &Writer{dir: dir, lines: make(chan []byte, 8192), done: make(chan struct{})}
	go w.run()
	return w, nil
}

func (w *Writer) Dropped() uint64 { return w.dropped.Load() }

// Write takes one or more complete lines (it copies p).
// Write queues a line; after Close it drops it (the last error of a failed
// start is still logged to standard output by the other half of Split).
func (w *Writer) Write(p []byte) (int, error) {
	line := append([]byte(nil), p...)
	w.closeMu.RLock()
	defer w.closeMu.RUnlock()
	if w.closed {
		w.dropped.Add(1)
		return len(p), nil
	}
	select {
	case w.lines <- line:
	default:
		w.dropped.Add(1)
	}
	return len(p), nil
}

// Close flushes buffered lines.
func (w *Writer) Close() {
	w.once.Do(func() {
		w.closeMu.Lock()
		w.closed = true
		close(w.lines)
		w.closeMu.Unlock()
	})
	<-w.done
}

func (w *Writer) run() {
	defer close(w.done)
	var f *os.File
	var buf *bufio.Writer
	day := ""
	flush := time.NewTicker(2 * time.Second)
	defer flush.Stop()
	closeFile := func() {
		if f != nil {
			buf.Flush()
			f.Close()
			f, buf = nil, nil
		}
	}
	defer closeFile()
	for {
		select {
		case line, ok := <-w.lines:
			if !ok {
				return
			}
			if d := Day(time.Now()); d != day || f == nil {
				closeFile()
				var err error
				os.MkdirAll(w.dir, 0755) // in case it was removed meanwhile
				f, err = os.OpenFile(filepath.Join(w.dir, d), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
				if err != nil {
					w.dropped.Add(1)
					f = nil
					continue
				}
				buf, day = bufio.NewWriterSize(f, 64<<10), d
			}
			buf.Write(line)
			if len(line) == 0 || line[len(line)-1] != '\n' {
				buf.WriteByte('\n')
			}
		case <-flush.C:
			if buf != nil {
				buf.Flush()
			}
		}
	}
}

// Split routes JSON log lines: access lines ("msg":"request") to access, the
// rest to service, and always to the original output (stdout).
type Split struct {
	Out             interface{ Write([]byte) (int, error) }
	Service, Access *Writer
}

func (s Split) Write(p []byte) (int, error) {
	n, err := s.Out.Write(p)
	if s.Access != nil && strings.Contains(string(p), `"msg":"request"`) {
		s.Access.Write(p)
	} else if s.Service != nil {
		s.Service.Write(p)
	}
	return n, err
}

// Prune deletes files of a category older than its retention and removes
// instance directories that are empty and unchanged for the retention (a
// running instance may not have written its first file yet). It returns the
// number of files removed.
func Prune(root, category string, now time.Time) (int, error) {
	keep, ok := Retention[category]
	if !ok {
		return 0, fmt.Errorf("unknown log category %q", category)
	}
	oldest := Day(now.Add(-keep))
	removed := 0
	base := Dir(root, category)
	entries, err := os.ReadDir(base)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	prune := func(dir string) {
		files, _ := os.ReadDir(dir)
		left := 0
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(f.Name(), ".jsonl") && f.Name() < oldest {
				if os.Remove(filepath.Join(dir, f.Name())) == nil {
					removed++
					continue
				}
			}
			left++
		}
		if info, err := os.Stat(dir); left == 0 && dir != base && err == nil && now.Sub(info.ModTime()) > keep {
			os.Remove(dir)
		}
	}
	for _, e := range entries {
		if e.IsDir() {
			prune(filepath.Join(base, e.Name()))
		}
	}
	prune(base)
	return removed, nil
}
