package httpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/control"
)

// A manual-only repository has no scheduled check.
func TestManualUpdatesHaveNoSchedule(t *testing.T) {
	st := tagSite(t)
	r := st.db.repos["team/app"]
	r.ManualUpdates = true
	st.db.repos["team/app"] = r
	code, view := st.call("u-admin", "GET", "/sourcegraph/api/admin/v1/repo?repo=team/app", "")
	sync, _ := view["sync"].(map[string]any)
	if code != 200 || sync["mode"] != "manual" || sync["next_check_at"] != nil {
		t.Fatalf("%d %v", code, sync)
	}
}

// Tags and manual updates are saved with a registration.
func TestRegisterTagsAndManual(t *testing.T) {
	st := tagSite(t)
	body := `{"name":"team/live","policy":{"branches":["main"],"count":3},"manual_updates":true,"tags":["test","Test","live"]}`
	if code, b := st.call("u-admin", "POST", "/sourcegraph/api/admin/v1/repos", strings.Replace(body, `"live"]`, `"a b"]`, 1), "Idempotency-Key", "badtag-k1"); code != 400 || errorCode(b) != "INVALID_TAG" {
		t.Fatalf("invalid tag: %d %v", code, b)
	}
	code, b := st.call("u-admin", "POST", "/sourcegraph/api/admin/v1/repos", body, "Idempotency-Key", "admin-k1")
	r := st.db.repos["team/live"]
	if code != 202 || !r.ManualUpdates || strings.Join(r.Tags, ",") != "test,live" || syncJobs(r, "queued") != 1 {
		t.Fatalf("admin: %d %v %+v", code, b, r)
	}
}

func tagSite(t *testing.T) *site {
	st := newSite(t, map[string]string{"admin": "u-admin", "bob": "u-bob"}, "u-admin")
	st.db.repos["team/app"] = control.Repository{ID: control.ID("team/app"), Name: "team/app", Enabled: true, Revision: 1}
	return st
}

func syncJobs(r control.Repository, state string) int {
	n := 0
	for _, j := range r.Jobs {
		if j.Kind == "sync" && j.State == state {
			n++
		}
	}
	return n
}

// Settings change tags and manual updates through the usual preview and save.
func TestSettingsTagsAndManual(t *testing.T) {
	st := tagSite(t)
	r := st.db.repos["team/app"]
	r.Policy = control.Policy{Branches: []string{"main"}, Count: 3}
	st.db.repos["team/app"] = r
	q := "?repo=team%2Fapp"
	pv := `{"policy":{"branches":["main"],"count":3},"enabled":true,"deleted":false,"tags":["alpha","Alpha","beta"],"manual_updates":true}`
	code, preview := st.call("u-admin", "POST", "/sourcegraph/api/admin/v1/repo/preview"+q, pv)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, preview)
	}
	patch := strings.TrimSuffix(pv, "}") + `,"preview":"` + preview["preview"].(string) + `"}`
	code, saved := st.call("u-admin", "PATCH", "/sourcegraph/api/admin/v1/repo"+q, patch, "If-Match", `"`+itoa(int64(preview["revision"].(float64)))+`"`)
	r = st.db.repos["team/app"]
	if code != 200 || strings.Join(r.Tags, ",") != "alpha,beta" || !r.ManualUpdates {
		t.Fatalf("save: %d %v %+v", code, saved, r)
	}
	// The catalog carries tags and the manual mode.
	rows, err := st.svc.Catalog(context.Background(), "")
	if err != nil || len(rows) != 1 || strings.Join(rows[0].Tags, ",") != "alpha,beta" || !rows[0].ManualUpdates {
		t.Fatalf("catalog: %v %+v", err, rows)
	}
}
