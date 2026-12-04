package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/naslog"
)

func TestServiceLogsFiltersAndSummarizes(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	write := func(instance string, at time.Time, line string) {
		dir := filepath.Join(naslog.Dir(root, naslog.Service), instance)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(filepath.Join(dir, naslog.Day(at)), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		f.WriteString(`{"time":"` + at.Format(time.RFC3339Nano) + `",` + line + "}\n")
	}
	write("a", now.Add(-time.Hour), `"level":"WARN","msg":"git_remote_failure","code":"GIT_FETCH_FAILED"`)
	write("b", now.Add(-2*time.Hour), `"level":"WARN","msg":"git_remote_failure","code":"GIT_FETCH_FAILED"`)
	write("b", now.Add(-30*time.Minute), `"level":"ERROR","msg":"bucket renewal failed"`)
	write("a", now.Add(-10*time.Minute), `"level":"INFO","msg":"request"`)
	write("a", now.Add(-50*time.Hour), `"level":"ERROR","msg":"too old"`)
	write("a", now, `not json`)

	// Another instance logging in -08:00: its line is newer although its text sorts lower.
	west := time.FixedZone("PST", -8*3600)
	write("c", now.Add(-5*time.Minute).In(west), `"level":"WARN","msg":"git_remote_failure","code":"GIT_FETCH_FAILED"`)
	if l := (&Service{Root: root}).ServiceLogs(ServiceLogQuery{Hours: 24})["lines"].([]map[string]any); l[0]["instance"] != "c" {
		t.Fatalf("newest first across time zones: %v", l)
	}
	os.RemoveAll(filepath.Join(naslog.Dir(root, naslog.Service), "c"))

	got := (&Service{Root: root}).ServiceLogs(ServiceLogQuery{Hours: 24})
	lines := got["lines"].([]map[string]any)
	if len(lines) != 3 || lines[0]["msg"] != "bucket renewal failed" || lines[0]["instance"] != "b" {
		t.Fatalf("lines %v", lines)
	}
	sums := got["summary"].([]*logSummary)
	if len(sums) != 2 || sums[0].Msg != "git_remote_failure" || sums[0].Count != 2 || sums[0].Code != "GIT_FETCH_FAILED" {
		t.Fatalf("summary %+v", sums)
	}
	errs := (&Service{Root: root}).ServiceLogs(ServiceLogQuery{Hours: 24, Level: "error", Limit: 1})
	if l := errs["lines"].([]map[string]any); len(l) != 1 || errs["truncated"] != false {
		t.Fatalf("errors only: %v", errs)
	}
	if l := (&Service{Root: root}).ServiceLogs(ServiceLogQuery{Hours: 72, Level: "error"})["lines"].([]map[string]any); len(l) != 2 {
		t.Fatalf("72 h window: %v", l)
	}
}

func TestServiceLogsReadsTheAccessLogByRequestID(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	dir := filepath.Join(naslog.Dir(root, naslog.Access), "a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := `{"time":"` + now.Add(-time.Minute).Format(time.RFC3339Nano) + `","level":"INFO","msg":"request","route":"/v1/","request_id":"R-1","status":200}` + "\n" +
		`{"time":"` + now.Format(time.RFC3339Nano) + `","level":"INFO","msg":"request","route":"/api/","request_id":"R-2"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, naslog.Day(now)), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Service{Root: root}
	// The run log has none of these lines; the access log defaults to level info.
	if l := s.ServiceLogs(ServiceLogQuery{Hours: 1, Level: "info"})["lines"].([]map[string]any); len(l) != 0 {
		t.Fatalf("run log: %v", l)
	}
	got := s.ServiceLogs(ServiceLogQuery{Hours: 1, Access: true, Contains: `"request_id":"R-1"`})
	l := got["lines"].([]map[string]any)
	if got["category"] != naslog.Access || len(l) != 1 || l[0]["request_id"] != "R-1" {
		t.Fatalf("access by request id: %v", got)
	}
	if l := s.ServiceLogs(ServiceLogQuery{Hours: 1, Access: true})["lines"].([]map[string]any); len(l) != 2 {
		t.Fatalf("all access lines: %v", l)
	}
}
