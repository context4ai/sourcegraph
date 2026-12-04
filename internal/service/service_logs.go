package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/naslog"
)

// ServiceLogQuery selects service log lines of every instance (the files on
// the data root) for administrators, so the logs can be read without a shell.
type ServiceLogQuery struct {
	Hours int    // window, 1 to 336 (14 days)
	Level string // lowest level: "info", "warn" (default) or "error"
	Limit int    // newest lines returned, 1 to 5000
	Msg   string // optional: only lines whose message contains this text
	// Access reads the access log (one line per request, level info) instead
	// of the run log; the default level is then info.
	Access bool
	// Contains keeps only lines whose raw JSON contains this text (e.g. a request id).
	Contains string
}

type logSummary struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Code  string `json:"code,omitempty"`
	Count int    `json:"count"`
	First string `json:"first"` // UTC
	Last  string `json:"last"`  // UTC

	first, last time.Time
}

var logLevels = map[string]int{"DEBUG": 0, "INFO": 1, "WARN": 2, "ERROR": 3}

// ServiceLogs returns a summary by level and message over the whole window and
// the newest matching lines, each with the instance directory it came from.
func (s *Service) ServiceLogs(q ServiceLogQuery) map[string]any {
	if q.Hours < 1 || q.Hours > 336 {
		q.Hours = 24
	}
	if q.Limit < 1 || q.Limit > 5000 {
		q.Limit = 500
	}
	min, ok := logLevels[strings.ToUpper(q.Level)]
	if !ok || strings.EqualFold(q.Level, "debug") {
		min = logLevels["WARN"]
		if q.Access {
			min = logLevels["INFO"]
		}
	}
	category := naslog.Service
	if q.Access {
		category = naslog.Access
	}
	now := s.now()
	from := now.Add(-time.Duration(q.Hours) * time.Hour)
	days := daysBetween(from.Unix(), now.Unix())
	// Instances may log in different time zones, so order by parsed time.
	type entry struct {
		at   time.Time
		line map[string]any
	}
	var lines []entry
	summary := map[string]*logSummary{}
	scanned := 0
	base := naslog.Dir(s.Root, category)
	dirs, _ := os.ReadDir(base)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		readLines(filepath.Join(base, d.Name()), days, func(raw []byte) {
			scanned++
			if q.Contains != "" && !strings.Contains(string(raw), q.Contains) {
				return
			}
			var line map[string]any
			if json.Unmarshal(raw, &line) != nil {
				return
			}
			level, _ := line["level"].(string)
			at, _ := line["time"].(string)
			msg, _ := line["msg"].(string)
			t, err := time.Parse(time.RFC3339Nano, at)
			if err != nil || t.Before(from) || logLevels[level] < min || (q.Msg != "" && !strings.Contains(msg, q.Msg)) {
				return
			}
			code, _ := line["code"].(string)
			key := level + "\x00" + msg + "\x00" + code
			sm := summary[key]
			if sm == nil {
				sm = &logSummary{Level: level, Msg: msg, Code: code, first: t, last: t}
				summary[key] = sm
			}
			sm.Count++
			if t.Before(sm.first) {
				sm.first = t
			}
			if t.After(sm.last) {
				sm.last = t
			}
			line["instance"] = d.Name()
			lines = append(lines, entry{t, line})
		})
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].at.After(lines[j].at) })
	truncated := len(lines) > q.Limit
	if truncated {
		lines = lines[:q.Limit]
	}
	out := make([]map[string]any, len(lines))
	for i, e := range lines {
		out[i] = e.line
	}
	sums := make([]*logSummary, 0, len(summary))
	for _, v := range summary {
		v.First, v.Last = v.first.UTC().Format(time.RFC3339Nano), v.last.UTC().Format(time.RFC3339Nano)
		sums = append(sums, v)
	}
	sort.Slice(sums, func(i, j int) bool {
		if sums[i].Count != sums[j].Count {
			return sums[i].Count > sums[j].Count
		}
		return sums[i].last.After(sums[j].last)
	})
	return map[string]any{
		"from": from.UTC().Format(time.RFC3339), "to": now.UTC().Format(time.RFC3339),
		"level": strings.ToLower(levelName(min)), "scanned_lines": scanned, "category": category,
		"summary": sums, "lines": out, "truncated": truncated,
	}
}

func levelName(n int) string {
	for k, v := range logLevels {
		if v == n {
			return k
		}
	}
	return "WARN"
}
