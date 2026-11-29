package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/querylog"
	"github.com/context4ai/sourcegraph/internal/stagetime"
)

// Refusals caused only by the request are warnings; a commit missing from
// local Git, an internal budget mistake and our own deadline stay errors.
func TestCallerRefusalsAreWarningsAndServiceFaultsErrors(t *testing.T) {
	for _, code := range []string{"INVALID_REVISION", "INVALID_LINE_RANGE", "LINE_RANGE_NOT_SATISFIABLE", "INVALID_READ_ITEMS", "READ_BUDGET_EXCEEDED", "FILE_NOT_FOUND"} {
		if failed, warned := outcome(contract.Fail(code, "x", 400)); failed || !warned {
			t.Fatalf("%s: failed=%v warned=%v", code, failed, warned)
		}
	}
	for _, code := range []string{"REVISION_NOT_FOUND", "INVALID_READ_BUDGET", "GIT_OPERATION_FAILED", "INDEX_NOT_READY"} {
		if failed, warned := outcome(contract.Fail(code, "x", 500)); !failed || warned {
			t.Fatalf("%s: failed=%v warned=%v", code, failed, warned)
		}
	}
	// Callers give up when the service is slow: a cancellation stays an error.
	if failed, warned := outcome(fmt.Errorf("read: %w", context.Canceled)); !failed || warned {
		t.Fatal("a canceled request counts as an error")
	}
	if failed, warned := outcome(context.DeadlineExceeded); !failed || warned {
		t.Fatal("our own deadline counts as an error")
	}
}

func readManyObservation(t *testing.T, s *Service) observation {
	t.Helper()
	for {
		select {
		case o := <-s.metrics.queue:
			if o.op == "read_many" {
				return o
			}
		default:
			t.Fatal("no read_many observation")
		}
	}
}

func TestReadManyCountsOnlyServiceItemFailuresAsErrors(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\n"})
	store := &querylog.FileStore{Path: filepath.Join(t.TempDir(), "errors.json")}
	s.QueryLogs = querylog.New(store)
	result, err := s.ReadMany(context.Background(), "org/repo", "main", []contract.ReadItemRequest{{Path: "ok.txt", StartLine: 1, EndLine: 2}, {Path: "missing.txt", StartLine: 1, EndLine: 2}, {Path: "ok.txt", StartLine: 9, EndLine: 10}})
	if err != nil || result.Items[0].File == nil || result.Items[1].Error == nil || result.Items[2].Error == nil {
		t.Fatalf("result: %+v %v", result, err)
	}
	if o := readManyObservation(t, s); o.failed || !o.warned {
		t.Fatalf("caller-only item failures: failed=%v warned=%v", o.failed, o.warned)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.QueryLogs.Run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows, err := store.Read(context.Background())
	if err != nil || len(rows) != 1 || rows[0].Level != "warning" || rows[0].Batch.Failed != 2 {
		t.Fatalf("log: %+v %v", rows, err)
	}
}

func TestCanceledReadIsLoggedWithSteps(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\n"})
	store := &querylog.FileStore{Path: filepath.Join(t.TempDir(), "errors.json")}
	s.QueryLogs = querylog.New(store)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "ok.txt", StartLine: 1, EndLine: 2})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("read: %v", err)
	}
	bg, stop := context.WithCancel(context.Background())
	stop()
	s.QueryLogs.Run(bg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows, err := store.Read(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("log: %+v %v", rows, err)
	}
	e := rows[0]
	if e.Code != "QUERY_CANCELED" || e.Level != "error" || len(e.Stages) == 0 || e.Stages[0].Name != "lock_wait" {
		t.Fatalf("entry: %+v", e)
	}
	final := 0
	for _, st := range e.Stages {
		if st.Final {
			final++
		}
	}
	if final != 1 {
		t.Fatalf("one step is the final one: %+v", e.Stages)
	}
}

// A fast refusal keeps no steps; the list never carries them.
func TestFastFailuresKeepNoSteps(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\n"})
	store := &querylog.FileStore{Path: filepath.Join(t.TempDir(), "errors.json")}
	s.QueryLogs = querylog.New(store)
	_, _ = s.Read(context.Background(), "org/repo", contract.ReadRequest{Revision: "main", Path: "missing.txt", StartLine: 1, EndLine: 2})
	bg, stop := context.WithCancel(context.Background())
	stop()
	s.QueryLogs.Run(bg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows, _ := store.Read(context.Background())
	if len(rows) != 1 || rows[0].Stages != nil || rows[0].Level != "warning" {
		t.Fatalf("entry: %+v", rows)
	}
}

func TestSlowReadsAreLoggedWithStepsAndBounded(t *testing.T) {
	var out lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(prev)
	slowReads.Lock()
	slowReads.minute, slowReads.logged, slowReads.suppressed = 0, 0, 0
	slowReads.Unlock()

	start := time.Now().Add(-2 * time.Second)
	ctx := stagetime.With(context.Background(), stagetime.New(start, "lock_wait"))
	stagetime.Enter(ctx, "git_content")
	s := &Service{}
	s.noteSlowRead(context.Background(), "org/repo", "read", time.Now(), nil) // fast
	s.noteSlowRead(ctx, "org/repo", "read", start, errors.New("failed"))      // in the query log
	for i := 0; i < slowReadLogsPerMinute+3; i++ {
		s.noteSlowRead(ctx, "org/repo", "read", start, nil)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != slowReadLogsPerMinute {
		t.Fatalf("logged %d lines, want %d", len(lines), slowReadLogsPerMinute)
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	stages, _ := first["stages"].([]any)
	if first["msg"] != "slow_query" || len(stages) != 2 {
		t.Fatalf("line: %s", lines[0])
	}
	slowReads.Lock()
	suppressed := slowReads.suppressed
	slowReads.Unlock()
	if suppressed != 3 {
		t.Fatalf("suppressed %d", suppressed)
	}
	// The next minute logs again and reports what was skipped.
	slowReads.Lock()
	slowReads.minute--
	slowReads.Unlock()
	s.noteSlowRead(ctx, "org/repo", "read", start, nil)
	lines = strings.Split(strings.TrimSpace(out.String()), "\n")
	var next map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &next); err != nil || len(lines) != slowReadLogsPerMinute+1 || next["suppressed_before"] != float64(3) {
		t.Fatalf("next minute: %d lines, %v", len(lines), next)
	}
	// Authentication counts: a quick query after a slow sign-in is slow.
	quick := stagetime.With(context.Background(), stagetime.New(time.Now().Add(-1500*time.Millisecond), "auth"))
	s.noteSlowRead(quick, "org/repo", "read", time.Now(), nil)
	if n := len(strings.Split(strings.TrimSpace(out.String()), "\n")); n != slowReadLogsPerMinute+2 {
		t.Fatalf("slow authentication not logged: %d lines", n)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// One service failure makes the batch an error, logged with that item's code.
func TestReadManyMixedItemsLogTheServiceFailure(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\n", "latin.txt": "caf\xe9\n"})
	store := &querylog.FileStore{Path: filepath.Join(t.TempDir(), "errors.json")}
	s.QueryLogs = querylog.New(store)
	result, err := s.ReadMany(context.Background(), "org/repo", "main", []contract.ReadItemRequest{{Path: "missing.txt", StartLine: 1, EndLine: 2}, {Path: "latin.txt", StartLine: 1, EndLine: 2}})
	if err != nil || result.Items[0].Error == nil || result.Items[1].Error == nil || result.Items[1].Error.Code != "UNSUPPORTED_TEXT_ENCODING" {
		t.Fatalf("result: %+v %v", result, err)
	}
	if o := readManyObservation(t, s); !o.failed || o.warned {
		t.Fatalf("mixed batch: failed=%v warned=%v", o.failed, o.warned)
	}
	bg, stop := context.WithCancel(context.Background())
	stop()
	s.QueryLogs.Run(bg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows, _ := store.Read(context.Background())
	if len(rows) != 1 || rows[0].Level != "error" || rows[0].Code != "UNSUPPORTED_TEXT_ENCODING" {
		t.Fatalf("log: %+v", rows)
	}
}

// The transport's timer (authentication) continues into the read's steps.
func TestReadContinuesTheTransportTimer(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\n"})
	store := &querylog.FileStore{Path: filepath.Join(t.TempDir(), "errors.json")}
	s.QueryLogs = querylog.New(store)
	timer := stagetime.New(time.Now().Add(-20*time.Millisecond), "auth")
	ctx, cancel := context.WithCancel(stagetime.With(context.Background(), timer))
	stagetime.Enter(ctx, "dispatch")
	cancel()
	_, _ = s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "ok.txt", StartLine: 1, EndLine: 2})
	bg, stop := context.WithCancel(context.Background())
	stop()
	s.QueryLogs.Run(bg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rows, _ := store.Read(context.Background())
	if len(rows) != 1 || len(rows[0].Stages) < 3 || rows[0].Stages[0].Name != "auth" || rows[0].Stages[1].Name != "dispatch" || rows[0].Stages[2].Name != "lock_wait" || rows[0].TotalMS < 20 {
		t.Fatalf("stages: %+v", rows)
	}
}
