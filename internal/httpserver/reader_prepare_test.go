package httpserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
)

const readerSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// readerSite has a public repository managed by alice; bob only reads it.
func readerSite(t *testing.T, enabled bool) (*site, string, string, string) {
	admin, alice, bob := hexID("admin")[:24], hexID("alice")[:24], hexID("bob")[:24]
	s := newSite(t, map[string]string{"admin": admin, "alice": alice, "bob": bob}, admin)
	s.svc.UseReaderPrepare(s.settings.ReaderPrepare)
	rev := s.settings.Snapshot().Access.Revision
	if _, err := s.settings.Update(context.Background(), sitesettings.AccessName, rev, []byte(`{"public_read":true,"allow_registration":true,"allow_user_repositories":false}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	s.setReaderPrepare(enabled)
	public := true
	head := strings.Repeat("a", 40)
	r := control.Repository{ID: control.ID("org/app"), Name: "org/app", Enabled: true, Revision: 1, PublicRead: &public, CreatorID: alice, Policy: control.Policy{Branches: []string{"main"}, Count: 10}, Heads: map[string]string{"main": head}, Versions: []control.Version{{Commit: head, Generation: 1}}}
	if err := s.db.Create(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return s, admin, alice, bob
}

func (s *site) setReaderPrepare(enabled bool) {
	section := s.settings.Snapshot().ReaderPrepare
	values := map[string]any{"enabled": enabled, "user_per_hour": 50, "user_active": 5, "repository_per_hour": 10, "repository_active": 10, "snapshots": 50, "retention_days": 7}
	body, _ := json.Marshal(values)
	if _, err := s.settings.Update(context.Background(), sitesettings.ReaderPrepareName, section.Revision, body, "sso:admin"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *site) prepare(user, kind, commit, key string) (int, map[string]any) {
	body, _ := json.Marshal(map[string]string{"kind": kind, "commit": commit})
	return s.call(user, "POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", string(body), "Idempotency-Key", key)
}

// The HTTP permission matrix: readers prepare content of a full SHA only;
// managers, administrators and the service credential keep every kind.
func TestReaderPrepareHTTP(t *testing.T) {
	s, admin, alice, bob := readerSite(t, true)
	cases := []struct {
		name, user, kind, commit string
		status                   int
		code                     string
	}{
		{"anonymous", "", "content", readerSHA, 401, ""},
		{"reader branch", bob, "content", "main", 400, "READER_PREPARE_REQUIRES_SHA"},
		{"reader index", bob, "index", readerSHA, 403, "REPOSITORY_MANAGEMENT_DENIED"},
		{"reader sync", bob, "sync", "", 403, "REPOSITORY_MANAGEMENT_DENIED"},
		{"reader content", bob, "content", readerSHA, 202, ""},
		{"manager index", alice, "index", strings.Repeat("c", 40), 202, ""},
		{"administrator content", admin, "content", strings.Repeat("d", 40), 202, ""},
	}
	for i, c := range cases {
		s.resetCooldown()
		code, body := s.prepare(c.user, c.kind, c.commit, "reader-key-"+string(rune('a'+i))+"-123")
		if code != c.status || (c.code != "" && errorCode(body) != c.code) {
			t.Errorf("%s: %d %v", c.name, code, body)
		}
		if c.name == "reader content" && (body["origin"] != "reader" || body["state"] != "queued") {
			t.Errorf("reader job: %v", body)
		}
	}
	s.resetCooldown()
	service := httptest.NewRequest("POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", strings.NewReader(`{"kind":"content","commit":"`+strings.Repeat("e", 40)+`"}`))
	service.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	service.Header.Set("Idempotency-Key", "service-key-1")
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, service)
	if w.Code != 202 || strings.Contains(w.Body.String(), `"origin":"reader"`) {
		t.Fatalf("service credential: %d %s", w.Code, w.Body.String())
	}
	// A token outside its scope is refused like any read.
	scoped := s.scopedToken(bob, "scoped", []string{"other"}, false)
	if code, body := s.bearer(scoped, "POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", `{"kind":"content","commit":"`+readerSHA+`"}`); code != 403 || !strings.Contains(body, "REPOSITORY_OUTSIDE_TOKEN_SCOPE") {
		t.Fatalf("scoped token: %d %s", code, body)
	}
	// Managers see who asked and the audit; readers see neither.
	_, managerView := s.call(alice, "GET", "/sourcegraph/v1/repo/availability?repo=org%2Fapp", "")
	_, readerView := s.call(bob, "GET", "/sourcegraph/v1/repo/availability?repo=org%2Fapp", "")
	if audit, _ := managerView["prepare_audit"].([]any); len(audit) != 4 || !strings.Contains(asJSON(managerView["jobs"]), `"requested_by":"sso:`+bob+`"`) || managerView["requesters"] == nil {
		t.Fatalf("manager view: %v", managerView)
	}
	if readerView["prepare_audit"] != nil || strings.Contains(asJSON(readerView["jobs"]), "requested_by") {
		t.Fatalf("reader view: %v", readerView)
	}
	if snapshots, _ := readerView["reader_snapshots"].(map[string]any); snapshots["quota_per_group"] != float64(50) {
		t.Fatalf("reader snapshots: %v", readerView["reader_snapshots"])
	}
	// Over the repository's hourly rate (the user limits raised; finished
	// tasks leave the queue): 429 with Retry-After and Detail.scope.
	section := s.settings.Snapshot().ReaderPrepare
	if _, err := s.settings.Update(context.Background(), sitesettings.ReaderPrepareName, section.Revision, []byte(`{"enabled":true,"user_per_hour":100,"user_active":100,"repository_per_hour":10,"repository_active":10,"snapshots":50,"retention_days":7}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		s.db.mu.Lock()
		r := s.db.repos["org/app"]
		for j := range r.Jobs {
			r.Jobs[j].State = "succeeded"
		}
		s.db.repos["org/app"] = r
		s.db.mu.Unlock()
		commit := strings.Repeat("f", 38) + string("0123456789abcdef"[i]) + "0"
		code, body := s.prepare(bob, "content", commit, "rate-key-"+string(rune('a'+i))+"-123")
		if code == 429 {
			if body["Detail"].(map[string]any)["scope"] != "repository" || body["Meta"].(map[string]any)["Retryable"] != true {
				t.Fatalf("limited: %v", body)
			}
			if i != 9 {
				t.Fatalf("limited after %d new tasks", i+1)
			}
			return
		}
		if code != 202 {
			t.Fatalf("task %d: %d %v", i, code, body)
		}
	}
	t.Fatal("the repository's reader rate was never reached")
}

// resetCooldown lets a manager queue again at once (ManualQueuedAt).
func (s *site) resetCooldown() {
	s.db.mu.Lock()
	defer s.db.mu.Unlock()
	r := s.db.repos["org/app"]
	r.ManualQueuedAt = time.Time{}
	s.db.repos["org/app"] = r
}

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// With the setting off, readers get the refusal they got before, and the
// capability is not advertised.
func TestReaderPrepareDisabled(t *testing.T) {
	s, _, alice, bob := readerSite(t, false)
	if code, body := s.prepare(bob, "content", readerSHA, "reader-key-off-1"); code != 403 || errorCode(body) != "REPOSITORY_MANAGEMENT_DENIED" {
		t.Fatalf("reader while off: %d %v", code, body)
	}
	if code, _ := s.prepare(alice, "content", readerSHA, "reader-key-off-2"); code != 202 {
		t.Fatalf("manager while off: %d", code)
	}
	_, caps := s.call("", "GET", "/sourcegraph/v1/capabilities", "")
	if strings.Contains(asJSON(caps), "prepare-content-reader") {
		t.Fatalf("capability while off: %v", caps)
	}
	s.setReaderPrepare(true)
	_, caps = s.call("", "GET", "/sourcegraph/v1/capabilities", "")
	if !strings.Contains(asJSON(caps), "prepare-content-reader") {
		t.Fatalf("capability while on: %v", caps)
	}
}

// MCP: token connections (default and tools=read) list prepare for readers;
// readers prepare content of a full SHA only; without a token prepare says
// how to sign in. With the setting off, listings are as before.
func TestReaderPrepareMCP(t *testing.T) {
	s, _, _, bob := readerSite(t, true)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"
	token := s.personalToken(bob)
	for _, path := range []string{endpoint, endpoint + "?tools=read"} {
		session := mcpSession(t, path, token)
		if names := toolNames(t, session); !strings.Contains(names, "prepare") {
			t.Fatalf("%s tools: %s", path, names)
		}
		if text, isErr := callText(t, session, "prepare", map[string]any{"repo": "org/app", "revision": "main", "content_only": true, "idempotency_key": "mcp-branch-1"}); !isErr || !strings.Contains(text, "READER_PREPARE_REQUIRES_SHA") {
			t.Fatalf("%s branch: %s", path, text)
		}
		if text, isErr := callText(t, session, "prepare", map[string]any{"repo": "org/app", "revision": readerSHA, "idempotency_key": "mcp-full-1"}); !isErr || !strings.Contains(text, "REPOSITORY_MANAGEMENT_DENIED") {
			t.Fatalf("%s full: %s", path, text)
		}
	}
	session := mcpSession(t, endpoint+"?tools=read", token)
	if text, isErr := callText(t, session, "prepare", map[string]any{"repo": "org/app", "revision": readerSHA, "content_only": true, "idempotency_key": "mcp-content-1"}); isErr || !strings.Contains(text, `origin\":\"reader`) {
		t.Fatalf("reader content: %s", text)
	}
	if text, isErr := callText(t, session, "prepare", map[string]any{"repo": "org/app", "revision": strings.Repeat("a", 40), "content_only": true, "idempotency_key": "mcp-ready-1"}); isErr || !strings.Contains(text, `stage\":\"ready`) {
		t.Fatalf("ready: %s", text)
	}
	anonymous := mcpSession(t, endpoint, "")
	if names := toolNames(t, anonymous); !strings.Contains(names, "prepare") {
		t.Fatalf("anonymous tools: %s", names)
	}
	if text, isErr := callText(t, anonymous, "prepare", map[string]any{"repo": "org/app", "revision": readerSHA, "content_only": true, "idempotency_key": "mcp-anon-1"}); !isErr || !strings.Contains(text, "LOGIN_REQUIRED") || !strings.Contains(text, "Authorization: Bearer") {
		t.Fatalf("anonymous prepare: %s", text)
	}
	s.setReaderPrepare(false)
	if names := toolNames(t, mcpSession(t, endpoint, "")); strings.Contains(names, "prepare") {
		t.Fatalf("anonymous tools while off: %s", names)
	}
	if names := toolNames(t, mcpSession(t, endpoint+"?tools=read", token)); strings.Contains(names, "prepare") {
		t.Fatalf("read-only reader tools while off: %s", names)
	}
}

// Reader requests, ready ones included, are bounded to 60 a minute per
// caller in each process before any repository work.
func TestReaderPrepareBurst(t *testing.T) {
	s, _, _, bob := readerSite(t, true)
	ready := strings.Repeat("a", 40)
	for i := 0; i < 61; i++ {
		code, body := s.prepare(bob, "content", ready, "burst-key-"+strings.Repeat("x", i%5)+string(rune('a'+i%26))+string(rune('a'+i/26))+"12345")
		if i < 60 && (code != 202 || body["stage"] != "ready") {
			t.Fatalf("request %d: %d %v", i, code, body)
		}
		if i == 60 && (code != 429 || body["Detail"].(map[string]any)["scope"] != "user") {
			t.Fatalf("burst: %d %v", code, body)
		}
	}
}
