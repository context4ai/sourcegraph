package httpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	deployment "github.com/context4ai/sourcegraph/config"
	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/publicsite"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/context4ai/sourcegraph/internal/sso"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// people also stores tokens (sso.APIKeyStore, sso.TemporaryKeyStore).
func (p *people) CreateAPIKey(_ context.Context, k sso.APIKey) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys == nil {
		p.keys = map[string]sso.APIKey{}
	}
	p.keys[k.Hash] = k
	return nil
}
func (p *people) ListAPIKeys(_ context.Context, owner, after string, limit int) ([]sso.APIKey, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []sso.APIKey{}
	for _, k := range p.keys {
		if k.UserID == owner && k.ID > after {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (p *people) deleteWhere(match func(sso.APIKey) bool) int {
	n := 0
	for hash, k := range p.keys {
		if match(k) {
			delete(p.keys, hash)
			n++
		}
	}
	return n
}
func (p *people) DeleteAPIKey(_ context.Context, owner, id string) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deleteWhere(func(k sso.APIKey) bool { return k.UserID == owner && k.ID == id }) == 0 {
		return false, nil
	}
	p.deleteWhere(func(k sso.APIKey) bool { return k.UserID == owner && k.ParentID == id })
	return true, nil
}
func (p *people) UpdateAPIKeyScope(_ context.Context, owner, id string, tags []string, excludePublic bool) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for hash, k := range p.keys {
		if k.UserID == owner && k.ID == id && !k.Temporary {
			k.Tags, k.ExcludePublic = tags, excludePublic
			p.keys[hash] = k
			p.deleteWhere(func(c sso.APIKey) bool { return c.UserID == owner && c.ParentID == id })
			return true, nil
		}
	}
	return false, nil
}
func (p *people) RenameScopeTag(_ context.Context, from, to string, dropFrom bool) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	changed := 0
	for hash, k := range p.keys {
		next := sso.RenameScope(k.Tags, from, to, dropFrom)
		if strings.Join(next, "\x00") == strings.Join(k.Tags, "\x00") {
			continue
		}
		changed++
		if k.Temporary {
			delete(p.keys, hash)
			continue
		}
		k.Tags = next
		p.keys[hash] = k
		changed += p.deleteWhere(func(c sso.APIKey) bool { return c.UserID == k.UserID && c.ParentID == k.ID })
	}
	return changed, nil
}
func (p *people) GetAPIKey(_ context.Context, owner, id string) (sso.APIKey, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range p.keys {
		if k.UserID == owner && k.ID == id {
			return k, nil
		}
	}
	return sso.APIKey{}, sso.ErrNotFound
}
func (p *people) CountTemporaryAPIKeys(_ context.Context, owner string, now time.Time) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, k := range p.keys {
		if k.UserID == owner && k.Temporary && k.Expires.After(now) {
			n++
		}
	}
	return n, nil
}
func (p *people) ExtendAPIKey(_ context.Context, id string, expires time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for hash, k := range p.keys {
		if k.ID == id && k.Temporary && k.Expires.Before(expires) {
			k.Expires = &expires
			p.keys[hash] = k
		}
	}
	return nil
}
func (p *people) PutCLICode(_ context.Context, c sso.CLICode) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.codes == nil {
		p.codes = map[string]sso.CLICode{}
	}
	p.codes[c.ID] = c
	return nil
}
func (p *people) TakeCLICode(_ context.Context, id string, now time.Time) (sso.CLICode, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.codes[id]
	delete(p.codes, id)
	if !ok || !c.Expires.After(now) {
		return sso.CLICode{}, sso.ErrNotFound
	}
	return c, nil
}

// toolResult calls a tool and decodes its JSON text.
func toolResult(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if len(res.Content) > 0 {
		if text, ok := res.Content[0].(*mcp.TextContent); ok {
			_ = json.Unmarshal([]byte(text.Text), &out)
		}
	}
	return out, res.IsError
}

// exchange posts a code from address (host:port) and decodes the answer.
func (s *site) exchange(code, address string) (int, map[string]any) {
	body, _ := json.Marshal(map[string]string{"code": code})
	r := httptest.NewRequest("POST", "/sourcegraph/auth/cli/exchange", strings.NewReader(string(body)))
	r.RemoteAddr = address
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// temporaryToken authorizes through session and exchanges the code.
func (s *site) temporaryToken(session *mcp.ClientSession, address string) string {
	s.t.Helper()
	out, isErr := toolResult(s.t, session, "authorize_cli", map[string]any{"client": "context"})
	if isErr {
		s.t.Fatalf("authorize_cli: %v", out)
	}
	code, body := s.exchange(out["code"].(string), address)
	if code != 200 {
		s.t.Fatalf("exchange: %d %v", code, body)
	}
	return body["token"].(string)
}

func TestAuthorizeCLIExchangesOneCodeForATemporaryToken(t *testing.T) {
	c := config.Defaults()
	c.PublicSites = []publicsite.Site{{Origin: "https://docs.example", Base: "/team"}}
	admin, bob := hexID("admin")[:24], hexID("bob")[:24]
	s := newSiteWith(t, c, map[string]string{"admin": admin, "bob": bob}, admin)
	rev := s.settings.Snapshot().Access.Revision
	if _, err := s.settings.Update(context.Background(), sitesettings.AccessName, rev, []byte(`{"public_read":true,"allow_registration":true,"allow_user_repositories":false}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"
	token := s.personalToken(bob)

	for _, path := range []string{endpoint, endpoint + "?tools=read"} {
		if names := toolNames(t, mcpSession(t, path, token)); !strings.Contains(names, "authorize_cli") {
			t.Fatalf("%s tools: %s", path, names)
		}
	}
	anonymous := mcpSession(t, endpoint, "")
	if out, isErr := toolResult(t, anonymous, "authorize_cli", nil); !isErr || out["code"] != "LOGIN_REQUIRED" {
		t.Fatalf("anonymous: %v", out)
	}
	session := mcpSession(t, endpoint, token)
	out, isErr := toolResult(t, session, "authorize_cli", map[string]any{"client": "context"})
	if isErr || !strings.HasPrefix(out["code"].(string), "sgc_") || out["exchange_path"] != "/auth/cli/exchange" || out["host"] != testOrigin+"/sourcegraph" || out["hosts"] != nil {
		t.Fatalf("authorize: %v", out)
	}
	if expires, _ := time.Parse(time.RFC3339, out["expires_at"].(string)); time.Until(expires) > 10*time.Minute || time.Until(expires) < 9*time.Minute {
		t.Fatalf("code expiry: %v", out["expires_at"])
	}
	// Only the digest is stored.
	s.people.mu.Lock()
	for id := range s.people.codes {
		if strings.Contains(id, out["code"].(string)) {
			t.Fatal("plaintext code stored")
		}
	}
	s.people.mu.Unlock()

	status, body := s.exchange(out["code"].(string), "192.0.2.1:1")
	if status != 200 || !strings.HasPrefix(body["token"].(string), "sgk_") || body["idle_seconds"] != float64(10800) || asJSON(body["scope"]) != `{"exclude_public":false,"tags":[]}` {
		t.Fatalf("exchange: %d %v", status, body)
	}
	expires, _ := time.Parse(time.RFC3339, body["expires_at"].(string))
	limit, _ := time.Parse(time.RFC3339, body["max_expires_at"].(string))
	if d := time.Until(expires); d > 3*time.Hour || d < 3*time.Hour-time.Minute {
		t.Fatalf("expires_at: %v", body["expires_at"])
	}
	if d := limit.Sub(expires); d != 21*time.Hour {
		t.Fatalf("max_expires_at - expires_at: %v", d)
	}
	for _, c := range []struct{ name, body string }{
		{"reused", `{"code":"` + out["code"].(string) + `"}`},
		{"unknown", `{"code":"sgc_unknown"}`},
		{"not a code", `{"code":"sgk_abc"}`},
	} {
		r := httptest.NewRequest("POST", "/sourcegraph/auth/cli/exchange", strings.NewReader(c.body))
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "INVALID_CODE") {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
	if code, body := s.bearer("", "POST", "/sourcegraph/auth/cli/exchange", `{"code":"sgc_x","extra":1}`); code != 400 || !strings.Contains(body, "INVALID_REQUEST") {
		t.Fatalf("unknown field: %d %s", code, body)
	}
	if code, _ := s.bearer("", "GET", "/sourcegraph/auth/cli/exchange", ""); code != 405 {
		t.Fatalf("GET: %d", code)
	}

	// The new token is listed with its kind and parent; it works for reads.
	temp := body["token"].(string)
	_, listing := s.bearer(token, "GET", "/sourcegraph/auth/api-keys", "")
	var keys struct{ Items []map[string]any }
	_ = json.Unmarshal([]byte(listing), &keys)
	kinds := map[bool]map[string]any{}
	for _, k := range keys.Items {
		kinds[k["temporary"] == true] = k
	}
	if k := kinds[true]; k == nil || k["read_only"] != true || k["parent_id"] != "k-"+bob[:8] || k["max_expires_at"] == nil || !strings.HasPrefix(k["name"].(string), "CLI · context · temporary · ") {
		t.Fatalf("temporary listing: %s", listing)
	}
	if k := kinds[false]; k == nil || k["read_only"] != false || k["parent_id"] != "" || k["max_expires_at"] != nil {
		t.Fatalf("personal listing: %s", listing)
	}
	if code, body := s.bearer(temp, "GET", "/sourcegraph/v1/repos", ""); code != 200 {
		t.Fatalf("temporary read: %d %s", code, body)
	}

	// A temporary token's connection offers retrieval only; it cannot authorize.
	tempSession := mcpSession(t, endpoint, temp)
	names := toolNames(t, tempSession)
	for _, hidden := range []string{"authorize_cli", "whoami", "personal_settings", "site_admin", "repository_settings"} {
		if strings.Contains(names, hidden) {
			t.Fatalf("temporary tools include %s: %s", hidden, names)
		}
	}
	if !strings.Contains(names, "search") {
		t.Fatalf("temporary tools: %s", names)
	}
	if res, err := tempSession.CallTool(context.Background(), &mcp.CallToolParams{Name: "authorize_cli", Arguments: map[string]any{}}); err == nil && !res.IsError {
		t.Fatal("temporary token authorized")
	}
}

func TestCLIExchangeRateLimit(t *testing.T) {
	admin := hexID("admin")[:24]
	s := newSite(t, map[string]string{"admin": admin}, admin)
	for i := 0; i < 20; i++ {
		if code, _ := s.exchange("sgc_unknown", "192.0.2.7:1"); code != 400 {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	r := httptest.NewRequest("POST", "/sourcegraph/auth/cli/exchange", strings.NewReader(`{"code":"sgc_unknown"}`))
	r.RemoteAddr = "192.0.2.7:1"
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	if w.Code != 429 || w.Header().Get("Retry-After") != "60" || !strings.Contains(w.Body.String(), "RATE_LIMITED") {
		t.Fatalf("limited: %d %s", w.Code, w.Body.String())
	}
	// Another client is not affected.
	if code, _ := s.exchange("sgc_unknown", "192.0.2.8:1"); code != 400 {
		t.Fatalf("other client: %d", code)
	}
}

func TestAuthorizeCLIRateLimitAndTemporaryTokenLimit(t *testing.T) {
	admin, bob := hexID("admin")[:24], hexID("bob")[:24]
	s := newSite(t, map[string]string{"admin": admin, "bob": bob}, admin)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/sourcegraph/mcp", s.personalToken(bob))
	for i := 0; i < sso.MaxTemporaryKeys; i++ {
		s.temporaryToken(session, "192.0.2."+string(rune('a'+i))+":1")
	}
	if out, isErr := toolResult(t, session, "authorize_cli", nil); !isErr || out["code"] != "TEMPORARY_TOKEN_LIMIT" {
		t.Fatalf("over the limit: %v", out)
	}
	// Expired temporary tokens do not count; expire two so that one more
	// exchange still leaves room for the authorizations below.
	s.people.mu.Lock()
	expired := 0
	for hash, k := range s.people.keys {
		if k.Temporary && expired < 2 {
			past := time.Now().Add(-time.Minute)
			k.Expires = &past
			s.people.keys[hash] = k
			expired++
		}
	}
	s.people.mu.Unlock()
	s.temporaryToken(session, "198.51.100.2:1")
	// 22 authorizations so far; the caller may authorize 30 times a minute.
	for i := 0; i < 8; i++ {
		if _, isErr := toolResult(t, session, "authorize_cli", nil); isErr {
			t.Fatalf("authorization %d refused", 23+i)
		}
	}
	if out, isErr := toolResult(t, session, "authorize_cli", nil); !isErr || out["code"] != "RATE_LIMITED" || out["retry_after_seconds"] != float64(60) {
		t.Fatalf("31st authorization: %v", out)
	}
}

// A temporary token retrieves and prepares content only; everything else
// answers TOKEN_READ_ONLY, and an administrator's temporary token is not an
// administrator.
func TestTemporaryTokenIsReadOnly(t *testing.T) {
	s, admin, _, _ := readerSite(t, true)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"
	adminToken := s.personalToken(admin)
	temp := s.temporaryToken(mcpSession(t, endpoint, adminToken), "192.0.2.1:1")

	allowed := []struct{ method, path, body string }{
		{"GET", "/sourcegraph/v1/repos", ""},
		{"GET", "/sourcegraph/v1/repo/availability?repo=org%2Fapp", ""},
		{"GET", "/sourcegraph/v1/tags", ""},
		{"POST", "/sourcegraph/v1/repo/scope-availability?repo=org%2Fapp", `{"revision":"main"}`},
	}
	for _, c := range allowed {
		if code, body := s.bearer(temp, c.method, c.path, c.body); code == 401 || code == 403 {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
		}
	}
	_, caps := s.bearer(temp, "GET", "/sourcegraph/v1/capabilities", "")
	if !strings.Contains(caps, `"cli-authorization"`) {
		t.Fatalf("capabilities: %s", caps)
	}
	denied := []struct{ method, path, body string }{
		{"GET", "/sourcegraph/auth/me", ""},
		{"GET", "/sourcegraph/auth/api-keys", ""},
		{"POST", "/sourcegraph/auth/api-keys", `{"name":"wider"}`},
		{"DELETE", "/sourcegraph/auth/api-keys/k-" + admin[:8], ""},
		{"GET", "/sourcegraph/auth/admin/users", ""},
		{"GET", "/sourcegraph/auth/users/search?q=a", ""},
		{"GET", "/sourcegraph/auth/code-credentials", ""},
		{"GET", "/sourcegraph/api/admin/settings/code-credentials", ""},
		{"GET", "/sourcegraph/api/admin/settings", ""},
		{"GET", "/sourcegraph/api/admin/v1/statistics", ""},
		{"GET", "/sourcegraph/api/admin/v1/repo?repo=org%2Fapp", ""},
		{"POST", "/sourcegraph/api/admin/v1/repos", register},
		{"POST", "/sourcegraph/v1/tags/rename", `{"from":"a","to":"b"}`},
		{"POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", `{"kind":"index","commit":"` + readerSHA + `"}`},
		{"POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", `{"kind":"sync"}`},
	}
	for _, c := range denied {
		if code, body := s.bearer(temp, c.method, c.path, c.body); code != 403 || !strings.Contains(body, "TOKEN_READ_ONLY") {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
		}
	}
	// The owner's own token still administers.
	if code, body := s.bearer(adminToken, "GET", "/sourcegraph/api/admin/v1/statistics", ""); code != 200 {
		t.Fatalf("administrator token: %d %s", code, body)
	}
	// Content preparation runs as an ordinary reader: not as an administrator.
	r := httptest.NewRequest("POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", strings.NewReader(`{"kind":"content","commit":"`+readerSHA+`"}`))
	r.Header.Set("Authorization", "Bearer "+temp)
	r.Header.Set("Idempotency-Key", "temp-http-content-1")
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"origin":"reader"`) {
		t.Fatalf("content prepare: %d %s", w.Code, w.Body.String())
	}

	// MCP: retrieval and content preparation, nothing else.
	session := mcpSession(t, endpoint, temp)
	names := toolNames(t, session)
	if !strings.Contains(names, "prepare") || strings.Contains(names, "site_admin") || strings.Contains(names, "authorize_cli") {
		t.Fatalf("tools: %s", names)
	}
	if out, isErr := toolResult(t, session, "prepare", map[string]any{"repo": "org/app", "revision": readerSHA, "idempotency_key": "temp-full-1"}); !isErr || out["code"] != "TOKEN_READ_ONLY" {
		t.Fatalf("full prepare: %v", out)
	}
	s.resetCooldown()
	if text, isErr := callText(t, session, "prepare", map[string]any{"repo": "org/app", "revision": strings.Repeat("c", 40), "content_only": true, "idempotency_key": "temp-content-1"}); isErr || !strings.Contains(text, `origin\":\"reader`) {
		t.Fatalf("content prepare: %s", text)
	}
	if text, isErr := callText(t, session, "availability", map[string]any{"repo": "org/app"}); isErr {
		t.Fatalf("availability: %s", text)
	}
}

// Deleting or rescoping the parent token, or renaming a tag in its scope,
// deletes its temporary tokens.
func TestTemporaryTokensFollowTheirParent(t *testing.T) {
	s, admin, _, bob := readerSite(t, true)
	s.db.mu.Lock()
	r := s.db.repos["org/app"]
	r.Tags = []string{"app"}
	s.db.repos["org/app"] = r
	s.db.mu.Unlock()
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"
	parent := s.personalToken(bob)
	parentID := "k-" + bob[:8]
	session := mcpSession(t, endpoint, parent)
	works := func(token string) int {
		code, _ := s.bearer(token, "GET", "/sourcegraph/v1/repos", "")
		return code
	}

	temp := s.temporaryToken(session, "192.0.2.1:1")
	if code, body := s.bearer(parent, "PATCH", "/sourcegraph/auth/api-keys/"+parentID, `{"tags":["app"],"exclude_public":false}`); code != 200 {
		t.Fatalf("rescope: %d %s", code, body)
	}
	if code := works(temp); code != 401 {
		t.Fatalf("after rescope: %d", code)
	}
	// The new temporary token carries the parent's new scope.
	temp = s.temporaryToken(session, "192.0.2.2:1")
	if code := works(temp); code != 200 {
		t.Fatalf("scoped temporary: %d", code)
	}
	if code, body := s.call(admin, "POST", "/sourcegraph/v1/tags/rename", `{"from":"app","to":"application"}`); code != 200 {
		t.Fatalf("rename: %d %v", code, body)
	}
	if code := works(temp); code != 401 {
		t.Fatalf("after tag rename: %d", code)
	}
	if code := works(parent); code != 200 {
		t.Fatalf("parent after rename: %d", code)
	}
	temp = s.temporaryToken(session, "192.0.2.3:1")
	// The parent is scoped now, so its owner deletes it in the browser.
	if code, body := s.call(bob, "DELETE", "/sourcegraph/auth/api-keys/"+parentID, ""); code != 200 || body["deleted"] != true {
		t.Fatalf("delete: %d %v", code, body)
	}
	if code := works(temp); code != 401 {
		t.Fatalf("after parent delete: %d", code)
	}
	// A code issued before its parent is deleted cannot be exchanged.
	other := s.personalToken(admin)
	out, _ := toolResult(t, mcpSession(t, endpoint, other), "authorize_cli", nil)
	if code, body := s.bearer(other, "DELETE", "/sourcegraph/auth/api-keys/k-"+admin[:8], ""); code != 200 {
		t.Fatalf("delete admin key: %d %s", code, body)
	}
	if code, body := s.exchange(out["code"].(string), "192.0.2.4:1"); code != 400 || errorCode(body) != "INVALID_CODE" {
		t.Fatalf("orphan code: %d %v", code, body)
	}
}

// hostTransport sends every request with Host host, a bearer token and the
// given headers, like a client reaching the site under that name.
type hostTransport struct {
	host, token string
	header      map[string]string
	base        http.RoundTripper
}

func (h hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.host
	if h.token != "" {
		r.Header.Set("Authorization", "Bearer "+h.token)
	}
	for k, v := range h.header {
		r.Header.Set(k, v)
	}
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// authorizeVia calls authorize_cli at endpoint as a client using host.
func authorizeVia(t *testing.T, endpoint string, via hostTransport) map[string]any {
	t.Helper()
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: via}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "host-test", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	out, isErr := toolResult(t, session, "authorize_cli", nil)
	if isErr {
		t.Fatalf("authorize_cli: %v", out)
	}
	return out
}

// exchangeVia posts the code to <host><exchange_path>, sent to server as host's name.
func exchangeVia(t *testing.T, server string, out map[string]any, base http.RoundTripper) (int, string) {
	t.Helper()
	u, err := url.Parse(out["host"].(string) + out["exchange_path"].(string))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequest("POST", server+u.Path, strings.NewReader(`{"code":"`+out["code"].(string)+`"}`))
	resp, err := (&http.Client{Transport: hostTransport{host: u.Host, base: base}}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// host is the API base the caller used, and <host><exchange_path> reaches
// the exchange: a prefixed default site, an extra public site, a
// root-mounted site and a host forwarded to it by another site.
func TestCLIHostIsTheCallersAPIBase(t *testing.T) {
	c := config.Defaults()
	c.PublicSites = []publicsite.Site{{Origin: "https://docs.example", Base: "/team"}}
	admin, bob := hexID("admin")[:24], hexID("bob")[:24]
	s := newSiteWith(t, c, map[string]string{"admin": admin, "bob": bob}, admin)
	token := s.personalToken(bob)
	server := httptest.NewServer(s.handler)
	defer server.Close()

	for _, c := range []struct{ name, host, path, want string }{
		{"default site", "site.test", "/sourcegraph/mcp", testOrigin + "/sourcegraph"},
		{"public site", "docs.example", "/team/sourcegraph/mcp", "https://docs.example/team/sourcegraph"},
	} {
		out := authorizeVia(t, server.URL+c.path, hostTransport{host: c.host, token: token})
		if out["host"] != c.want || out["exchange_path"] != "/auth/cli/exchange" {
			t.Fatalf("%s: %v", c.name, out)
		}
		if status, body := exchangeVia(t, server.URL, out, nil); status != 200 || !strings.Contains(body, `"token":"sgk_`) {
			t.Fatalf("%s exchange: %d %s", c.name, status, body)
		}
	}

	// Another site forwards a configured address of this deployment here;
	// the caller gets the address it used.
	site, err := url.Parse(deployment.Load().SiteAddresses()[0])
	if err != nil || site.Path != "/sourcegraph" {
		t.Fatalf("deployment site %v: %v", site, err)
	}
	upstream := httptest.NewTLSServer(s.handler)
	defer upstream.Close()
	direct := upstream.Client().Transport
	old := forwardTransport
	forwardTransport = direct
	defer func() { forwardTransport = old }()
	front := httptest.NewServer(ForwardHosts([]config.ForwardHost{{Host: site.Host, Upstream: upstream.URL}}, http.NotFoundHandler()))
	defer front.Close()
	out := authorizeVia(t, front.URL+"/sourcegraph/mcp", hostTransport{host: site.Host, token: token})
	if out["host"] != site.String() {
		t.Fatalf("forwarded: %v, want %s", out, site)
	}
	if status, body := exchangeVia(t, front.URL, out, nil); status != 200 {
		t.Fatalf("forwarded exchange: %d %s", status, body)
	}

	// A client cannot name another address: not one of the deployment's
	// sites, or not delivered by a trusted proxy.
	out = authorizeVia(t, upstream.URL+"/sourcegraph/mcp", hostTransport{host: "site.test", token: token, base: direct, header: map[string]string{"X-Forwarded-Host": "evil.example"}})
	if out["host"] != testOrigin+"/sourcegraph" {
		t.Fatalf("unknown forwarded host: %v", out)
	}
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "192.0.2.9:1234"
		s.handler.ServeHTTP(w, r)
	}))
	defer untrusted.Close()
	out = authorizeVia(t, untrusted.URL+"/sourcegraph/mcp", hostTransport{host: "site.test", token: token, base: untrusted.Client().Transport, header: map[string]string{"X-Forwarded-Host": site.Host}})
	if out["host"] != testOrigin+"/sourcegraph" {
		t.Fatalf("untrusted peer: %v", out)
	}

	publicsite.SetRoot(true)
	defer publicsite.SetRoot(false)
	root := httptest.NewTLSServer(publicsite.RootWrap(s.handler))
	defer root.Close()
	out = authorizeVia(t, root.URL+"/mcp", hostTransport{host: "site.test", token: token, base: root.Client().Transport})
	if out["host"] != testOrigin {
		t.Fatalf("root-mounted: %v", out)
	}
	if status, body := exchangeVia(t, root.URL, out, root.Client().Transport); status != 200 {
		t.Fatalf("root-mounted exchange: %d %s", status, body)
	}
}

func TestCLIExchangeRefusesTrailingDataAndFrozenSites(t *testing.T) {
	admin := hexID("admin")[:24]
	s := newSite(t, map[string]string{"admin": admin}, admin)
	if code, body := s.bearer("", "POST", "/sourcegraph/auth/cli/exchange", `{"code":"sgc_x"} {"code":"sgc_y"}`); code != 400 || !strings.Contains(body, "INVALID_REQUEST") {
		t.Fatalf("trailing data: %d %s", code, body)
	}
	c := config.Defaults()
	c.ReadOnly = true
	frozen := newSiteWith(t, c, map[string]string{"admin": admin}, admin)
	if code, body := frozen.bearer("", "POST", "/sourcegraph/auth/cli/exchange", `{"code":"sgc_x"}`); code != 503 || !strings.Contains(body, "SITE_FROZEN") {
		t.Fatalf("frozen exchange: %d %s", code, body)
	}
	server := httptest.NewServer(frozen.handler)
	defer server.Close()
	if out, isErr := toolResult(t, mcpSession(t, server.URL+"/sourcegraph/mcp", frozen.personalToken(admin)), "authorize_cli", nil); !isErr || out["code"] != "SITE_FROZEN" {
		t.Fatalf("frozen authorize: %v", out)
	}
}

// authorize_cli is limited per user, whichever personal token asks.
func TestAuthorizeCLIRateLimitIsPerUser(t *testing.T) {
	admin, bob := hexID("admin")[:24], hexID("bob")[:24]
	s := newSite(t, map[string]string{"admin": admin, "bob": bob}, admin)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"
	first, second := mcpSession(t, endpoint, s.personalToken(bob)), mcpSession(t, endpoint, s.scopedToken(bob, "second", nil, false))
	for i := 0; i < 30; i++ {
		session := first
		if i%2 == 1 {
			session = second
		}
		if out, isErr := toolResult(t, session, "authorize_cli", nil); isErr {
			t.Fatalf("authorization %d: %v", i+1, out)
		}
	}
	if out, isErr := toolResult(t, second, "authorize_cli", nil); !isErr || out["code"] != "RATE_LIMITED" {
		t.Fatalf("31st authorization of the user: %v", out)
	}
	if _, isErr := toolResult(t, mcpSession(t, endpoint, s.personalToken(admin)), "authorize_cli", nil); isErr {
		t.Fatal("another user is limited too")
	}
}

// The owner cannot rescope a temporary token; refused requests do not
// extend it, admitted ones do.
func TestTemporaryTokenScopeAndExtension(t *testing.T) {
	admin, bob := hexID("admin")[:24], hexID("bob")[:24]
	s := newSite(t, map[string]string{"admin": admin, "bob": bob}, admin)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	temp := s.temporaryToken(mcpSession(t, server.URL+"/sourcegraph/mcp", s.personalToken(bob)), "192.0.2.1:1")
	var id, hash string
	s.people.mu.Lock()
	for h, k := range s.people.keys {
		if k.Temporary {
			id, hash = k.ID, h
		}
	}
	s.people.mu.Unlock()
	if code, body := s.call(bob, "PATCH", "/sourcegraph/auth/api-keys/"+id, `{"tags":["x"],"exclude_public":true}`); code != 400 || errorCode(body) != "TEMPORARY_TOKEN_SCOPE_FIXED" {
		t.Fatalf("rescope temporary: %d %v", code, body)
	}
	// As if last extended an hour ago.
	expires := func() time.Time {
		s.people.mu.Lock()
		defer s.people.mu.Unlock()
		return *s.people.keys[hash].Expires
	}
	s.people.mu.Lock()
	k := s.people.keys[hash]
	earlier := time.Now().Add(2 * time.Hour).UTC()
	k.Expires = &earlier
	s.people.keys[hash] = k
	s.people.mu.Unlock()
	for _, path := range []string{"/sourcegraph/auth/me", "/sourcegraph/api/admin/v1/statistics", "/sourcegraph/api/admin/v1/repo?repo=org%2Fapp"} {
		if code, _ := s.bearer(temp, "GET", path, ""); code != 403 {
			t.Fatalf("%s: %d", path, code)
		}
	}
	// Preparation passes the route gate but is refused by its own checks.
	if code, _ := s.bearer(temp, "POST", "/sourcegraph/api/admin/v1/repo/prepare?repo=org%2Fapp", `{"kind":"index","commit":"`+strings.Repeat("a", 40)+`"}`); code < 400 || code >= 500 {
		t.Fatalf("refused preparation: %d", code)
	}
	if !expires().Equal(earlier) {
		t.Fatalf("refused requests extended the token to %v", expires())
	}
	if code, _ := s.bearer(temp, "GET", "/sourcegraph/v1/repos", ""); code != 200 {
		t.Fatalf("read: %d", code)
	}
	if d := time.Until(expires()); d < 3*time.Hour-time.Minute {
		t.Fatalf("admitted read did not extend: %v left", d)
	}
}
