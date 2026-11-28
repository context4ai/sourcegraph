package httpserver

import (
	"context"
	"encoding/json"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/querylog"
	"github.com/context4ai/sourcegraph/internal/service"
	"net/http"
	"strconv"
	"time"
)

// repoQueryErrorsPath lists one repository's query errors for its managers
// (and site administrators); the site-wide list below stays admin-only.
const repoQueryErrorsPath = Prefix + "/api/admin/v1/repo/query-errors"

// Mounted only behind the site-settings administrator session guard.
func queryErrors(w http.ResponseWriter, r *http.Request, s *service.Service) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != "GET" && r.Method != "DELETE" {
		w.Header().Set("Allow", "GET, DELETE")
		writeError(w, "", 405, "METHOD_NOT_ALLOWED", "Use GET or DELETE.")
		return
	}
	for k, v := range r.URL.Query() {
		if (k != "after" && k != "id" && k != "repo" && k != "limit") || len(v) != 1 || len(v[0]) > 256 {
			writeError(w, "", 400, "INVALID_REQUEST", "Use id, or after, repo and limit.")
			return
		}
	}
	if s.QueryLogs == nil {
		writeError(w, "", 503, "ERROR_LOGS_UNAVAILABLE", "Query logs are unavailable.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if r.Method == "DELETE" {
		if r.URL.RawQuery != "" {
			writeError(w, "", 400, "INVALID_REQUEST", "Clear does not accept query parameters.")
			return
		}
		if err := s.QueryLogs.Store.Clear(ctx); err != nil {
			writeError(w, "", 503, "ERROR_LOGS_UNAVAILABLE", "Query logs could not be cleared.")
			return
		}
		json.NewEncoder(w).Encode(map[string]bool{"cleared": true})
		return
	}
	rows, err := s.QueryLogs.Store.Read(ctx)
	if err != nil {
		writeError(w, "", 503, "ERROR_LOGS_UNAVAILABLE", "Query logs could not be loaded.")
		return
	}
	if id := r.URL.Query().Get("id"); id != "" {
		for _, entry := range rows {
			if entry.ID == id {
				json.NewEncoder(w).Encode(entry)
				return
			}
		}
		writeError(w, "", 404, "ERROR_LOG_NOT_FOUND", "Log expired or does not exist.")
		return
	}
	q := r.URL.Query()
	page, err := queryErrorPage(rows, q.Get("repo"), q.Get("after"), q.Get("limit"))
	if err != nil {
		ce := err.(*contract.Error)
		writeError(w, "", ce.HTTPStatus, ce.Code, ce.Message)
		return
	}
	page["dropped_current_instance"] = s.QueryLogs.Dropped.Load()
	page["write_failures_current_instance"] = s.QueryLogs.WriteFailures.Load()
	json.NewEncoder(w).Encode(page)
}

// queryErrorPage returns one page of query errors, newest first, optionally
// for one repository: limit entries (default 50, at most 100) after the
// cursor, the total count for the filter, and the next cursor. Context and
// query fragments stay out of list pages (detail by id only).
func queryErrorPage(rows []querylog.Entry, repo, after, limit string) (map[string]any, error) {
	size := 50
	if limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 || n > 100 {
			return nil, contract.Fail("INVALID_REQUEST", "limit must be 1 to 100.", 400)
		}
		size = n
	}
	if repo != "" {
		kept := rows[:0:0]
		for _, e := range rows {
			if e.Repository == repo {
				kept = append(kept, e)
			}
		}
		rows = kept
	}
	start := 0
	if after != "" {
		found := false
		for i, entry := range rows {
			if entry.ID == after {
				start, found = i+1, true
				break
			}
		}
		if !found {
			return nil, contract.Fail("ERROR_LOG_LIST_CHANGED", "Log retention changed; refresh the first page.", 409)
		}
	}
	end := min(start+size, len(rows))
	items := append([]querylog.Entry{}, rows[start:end]...)
	for i := range items {
		items[i].Context = ""
		items[i].SuggestedQuery = ""
		items[i].QueryFragment = ""
		items[i].Stages, items[i].TotalMS = nil, 0
	}
	next := ""
	if end < len(rows) && end > start {
		next = rows[end-1].ID
	}
	return map[string]any{"items": items, "next_cursor": next, "total": len(rows), "retention_limit": querylog.Limit}, nil
}
