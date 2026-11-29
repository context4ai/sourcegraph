package sso

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
)

// keyStore adds what temporary keys need to authStore and counts extensions.
type keyStore struct {
	*authStore
	codes   map[string]CLICode
	extends atomic.Int64
	// childErr fails deleting temporary keys after their parent changed.
	childErr error
}

func (s *keyStore) CreateAPIKey(_ context.Context, k APIKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[k.Hash] = k
	return nil
}
func (s *keyStore) ListAPIKeys(context.Context, string, string, int) ([]APIKey, error) {
	return nil, nil
}

// deleteChildren deletes the temporary keys of id; s.mu is held.
func (s *keyStore) deleteChildren(owner, id string) (int, error) {
	if s.childErr != nil {
		return 0, s.childErr
	}
	n := 0
	for hash, k := range s.keys {
		if k.UserID == owner && k.ParentID == id {
			delete(s.keys, hash)
			n++
		}
	}
	return n, nil
}
func (s *keyStore) DeleteAPIKey(_ context.Context, owner, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, k := range s.keys {
		if k.UserID == owner && k.ID == id {
			delete(s.keys, hash)
			_, err := s.deleteChildren(owner, id)
			return true, err
		}
	}
	return false, nil
}
func (s *keyStore) UpdateAPIKeyScope(_ context.Context, owner, id string, tags []string, excludePublic bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, k := range s.keys {
		if k.UserID == owner && k.ID == id && !k.Temporary {
			k.Tags, k.ExcludePublic = tags, excludePublic
			s.keys[hash] = k
			_, err := s.deleteChildren(owner, id)
			return true, err
		}
	}
	return false, nil
}
func (s *keyStore) RenameScopeTag(_ context.Context, from, to string, dropFrom bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := 0
	for hash, k := range s.keys {
		next := RenameScope(k.Tags, from, to, dropFrom)
		if strings.Join(next, "\x00") == strings.Join(k.Tags, "\x00") {
			continue
		}
		changed++
		if k.Temporary {
			delete(s.keys, hash)
			continue
		}
		k.Tags = next
		s.keys[hash] = k
		n, err := s.deleteChildren(k.UserID, k.ID)
		if changed += n; err != nil {
			return changed, err
		}
	}
	return changed, nil
}
func (s *keyStore) GetAPIKey(_ context.Context, owner, id string) (APIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keys {
		if k.UserID == owner && k.ID == id {
			return k, nil
		}
	}
	return APIKey{}, ErrNotFound
}
func (s *keyStore) CountTemporaryAPIKeys(_ context.Context, owner string, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range s.keys {
		if k.UserID == owner && k.Temporary && k.Expires.After(now) {
			n++
		}
	}
	return n, nil
}
func (s *keyStore) ExtendAPIKey(_ context.Context, id string, expires time.Time) error {
	s.extends.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	for hash, k := range s.keys {
		if k.ID == id {
			k.Expires = &expires
			s.keys[hash] = k
		}
	}
	return nil
}
func (s *keyStore) PutCLICode(_ context.Context, c CLICode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes[c.ID] = c
	return nil
}
func (s *keyStore) TakeCLICode(_ context.Context, id string, now time.Time) (CLICode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.codes[id]
	delete(s.codes, id)
	if !ok || !c.Expires.After(now) {
		return CLICode{}, ErrNotFound
	}
	return c, nil
}

func cliFixture(t *testing.T) (*Handler, *keyStore, *clock) {
	t.Helper()
	h, base, c := authFixture(t)
	s := &keyStore{authStore: base, codes: map[string]CLICode{}}
	h.store, h.now = s, c.now
	base.mu.Lock()
	k := base.keys[digest(testRaw)]
	k.Tags, k.Expires = []string{"live"}, nil
	base.keys[digest(testRaw)] = k
	base.mu.Unlock()
	return h, s, c
}

// parentContext is the identity of the fixture's personal key after a live lookup.
func parentContext(t *testing.T, h *Handler) context.Context {
	t.Helper()
	ctx, err := h.RecheckAPIKey(context.Background(), "Bearer "+testRaw)
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func bearerRequest(h *Handler, raw string, query bool) (int, context.Context) {
	r := httptest.NewRequest("POST", "/v1/repo/read", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	var ok bool
	if query {
		r, ok = h.AuthorizeAPIKeyForQuery(w, r)
	} else {
		r, ok = h.AuthorizeAPIKey(w, r)
	}
	if !ok {
		return w.Code, r.Context()
	}
	// Admitted: the use counts, as the site does after its checks.
	h.TouchAPIKey(r.Context(), "Bearer "+raw)
	return 200, r.Context()
}

func TestCLICodeIsExchangedOnceForATemporaryReadOnlyKey(t *testing.T) {
	h, s, now := cliFixture(t)
	grant, err := h.AuthorizeCLI(parentContext(t, h), " context ")
	if err != nil || !strings.HasPrefix(grant.Code, "sgc_") || grant.ParentID != "k1" || grant.Client != "context" || !grant.Expires.Equal(now.now().UTC().Add(CLICodeLifetime)) {
		t.Fatalf("authorize: %+v %v", grant, err)
	}
	key, err := h.ExchangeCLICode(context.Background(), grant.Code)
	if err != nil {
		t.Fatal(err)
	}
	at := now.now().UTC()
	if !key.Temporary || !key.ReadOnly || key.ParentID != "k1" || key.UserID != "u1" || strings.Join(key.Tags, ",") != "live" || !key.Expires.Equal(at.Add(3*time.Hour)) || !key.MaxExpires.Equal(at.Add(24*time.Hour)) {
		t.Fatalf("key: %+v", key)
	}
	if !strings.HasPrefix(key.Name, "CLI · context · temporary · ") || len(key.Key) != 47 {
		t.Fatalf("name or token: %q", key.Name)
	}
	if stored, e := s.GetAPIKey(context.Background(), "u1", key.ID); e != nil || stored.Key != "" || stored.Hash != digest(key.Key) {
		t.Fatalf("stored temporary key keeps its full value: %+v %v", stored, e)
	}
	if _, err = h.ExchangeCLICode(context.Background(), grant.Code); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("reuse: %v", err)
	}
	if _, err = h.ExchangeCLICode(context.Background(), "sgc_unknown"); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("unknown: %v", err)
	}
	late, _ := h.AuthorizeCLI(parentContext(t, h), "")
	now.add(CLICodeLifetime + time.Second)
	if _, err = h.ExchangeCLICode(context.Background(), late.Code); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("expired: %v", err)
	}
	if len(s.codes) != 0 {
		t.Fatalf("codes left: %d", len(s.codes))
	}
	// The temporary key cannot authorize another, and its identity is read-only.
	code, ctx := bearerRequest(h, key.Key, true)
	if code != 200 || !identity.ReadOnlyToken(ctx) {
		t.Fatalf("temporary key: %d", code)
	}
	if _, err = h.AuthorizeCLI(ctx, ""); !errors.Is(err, ErrTokenReadOnly) {
		t.Fatalf("temporary authorizes: %v", err)
	}
	if _, err = h.AuthorizeCLI(identity.WithAnonymous(context.Background(), "anonymous:x"), ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("anonymous authorizes: %v", err)
	}
}

func TestTemporaryKeyLimitCountsUnexpiredKeys(t *testing.T) {
	h, s, now := cliFixture(t)
	for i := 0; i < MaxTemporaryKeys-1; i++ {
		grant, _ := h.AuthorizeCLI(parentContext(t, h), "")
		if _, err := h.ExchangeCLICode(context.Background(), grant.Code); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	// A code issued below the limit is still refused when the limit is reached
	// before it is exchanged.
	spare, err := h.AuthorizeCLI(parentContext(t, h), "")
	if err != nil {
		t.Fatal(err)
	}
	last, _ := h.AuthorizeCLI(parentContext(t, h), "")
	if _, err = h.ExchangeCLICode(context.Background(), last.Code); err != nil {
		t.Fatal(err)
	}
	if _, err = h.AuthorizeCLI(parentContext(t, h), ""); !errors.Is(err, ErrTemporaryKeyLimit) {
		t.Fatalf("authorize over the limit: %v", err)
	}
	if _, err = h.ExchangeCLICode(context.Background(), spare.Code); !errors.Is(err, ErrTemporaryKeyLimit) {
		t.Fatalf("exchange over the limit: %v", err)
	}
	var grant CLIAuthorization
	now.add(TemporaryKeyIdle)
	grant, _ = h.AuthorizeCLI(parentContext(t, h), "")
	if _, err := h.ExchangeCLICode(context.Background(), grant.Code); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if n, _ := s.CountTemporaryAPIKeys(context.Background(), "u1", now.now()); n != 1 {
		t.Fatalf("live temporary keys: %d", n)
	}
}

// A used temporary key stays valid TemporaryKeyIdle after its last use,
// writing at most every five minutes, and never past its 24-hour cap.
func TestTemporaryKeySlidesUntilItsCap(t *testing.T) {
	h, s, now := cliFixture(t)
	grant, _ := h.AuthorizeCLI(parentContext(t, h), "")
	key, err := h.ExchangeCLICode(context.Background(), grant.Code)
	if err != nil {
		t.Fatal(err)
	}
	stored := func() time.Time {
		k, _ := s.GetAPIKey(context.Background(), "u1", key.ID)
		return *k.Expires
	}
	now.add(4 * time.Minute)
	if code, _ := bearerRequest(h, key.Key, true); code != 200 || s.extends.Load() != 0 {
		t.Fatalf("within five minutes: %d, %d writes", code, s.extends.Load())
	}
	now.add(2 * time.Minute)
	if code, _ := bearerRequest(h, key.Key, true); code != 200 || s.extends.Load() != 1 || !stored().Equal(now.now().UTC().Add(TemporaryKeyIdle)) {
		t.Fatalf("after six minutes: %d, %d writes, %v", code, s.extends.Load(), stored())
	}
	// Further uses within five minutes, cached or live, do not write again.
	for i := 0; i < 3; i++ {
		now.add(time.Minute)
		bearerRequest(h, key.Key, true)
		bearerRequest(h, key.Key, false)
	}
	if n := s.extends.Load(); n != 1 {
		t.Fatalf("writes after repeated use: %d", n)
	}
	// Used every two hours it lives 24 hours, no more.
	created := key.Created
	for now.now().Before(created.Add(TemporaryKeyLifetime - 2*time.Hour)) {
		now.add(2 * time.Hour)
		if code, _ := bearerRequest(h, key.Key, false); code != 200 {
			t.Fatalf("at %v: %d", now.now().Sub(created), code)
		}
	}
	if !stored().Equal(*key.MaxExpires) {
		t.Fatalf("expiry %v, cap %v", stored(), key.MaxExpires)
	}
	now.add(created.Add(TemporaryKeyLifetime).Sub(now.now()) + time.Second)
	if code, _ := bearerRequest(h, key.Key, true); code != 401 {
		t.Fatalf("after the cap: %d", code)
	}
}

func TestIdleTemporaryKeyExpires(t *testing.T) {
	h, _, now := cliFixture(t)
	grant, _ := h.AuthorizeCLI(parentContext(t, h), "")
	key, _ := h.ExchangeCLICode(context.Background(), grant.Code)
	if code, _ := bearerRequest(h, key.Key, true); code != 200 {
		t.Fatalf("fresh: %d", code)
	}
	now.add(TemporaryKeyIdle + time.Second)
	for _, query := range []bool{true, false} {
		if code, _ := bearerRequest(h, key.Key, query); code != 401 {
			t.Fatalf("idle (query %v): %d", query, code)
		}
	}
}

// An administrator's temporary key carries no administrator identity and is
// refused by routes that accept a browser session.
func TestTemporaryKeyOfAnAdministrator(t *testing.T) {
	h, s, _ := cliFixture(t)
	s.mu.Lock()
	s.admins = []string{"u1"}
	s.mu.Unlock()
	_, parent := bearerRequest(h, testRaw, false)
	if !identity.IsAdmin(parent) {
		t.Fatal("the personal key of an administrator administers")
	}
	grant, _ := h.AuthorizeCLI(parentContext(t, h), "")
	key, _ := h.ExchangeCLICode(context.Background(), grant.Code)
	for _, query := range []bool{true, false} {
		code, ctx := bearerRequest(h, key.Key, query)
		if code != 200 || identity.IsAdmin(ctx) || identity.TokenOwnerAdmin(ctx) || !identity.ReadOnlyToken(ctx) {
			t.Fatalf("temporary key (query %v): %d admin=%v", query, code, identity.IsAdmin(ctx))
		}
	}
	r := httptest.NewRequest("GET", Prefix+"me", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	w := httptest.NewRecorder()
	if _, ok := h.Authorize(w, r, false); ok || w.Code != 403 || !strings.Contains(w.Body.String(), "TOKEN_READ_ONLY") {
		t.Fatalf("session route: %d %s", w.Code, w.Body.String())
	}
}

// A code whose parent key is gone, expired or whose owner is disabled
// cannot be exchanged.
func TestCLICodeFollowsItsParent(t *testing.T) {
	h, s, now := cliFixture(t)
	gone, _ := h.AuthorizeCLI(parentContext(t, h), "")
	disabled, _ := h.AuthorizeCLI(parentContext(t, h), "")
	expired, _ := h.AuthorizeCLI(parentContext(t, h), "")
	s.mu.Lock()
	s.users["u1"] = User{ID: "u1", Enabled: false}
	s.mu.Unlock()
	if _, err := h.ExchangeCLICode(context.Background(), disabled.Code); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("disabled owner: %v", err)
	}
	s.mu.Lock()
	s.users["u1"] = User{ID: "u1", Enabled: true}
	s.mu.Unlock()
	s.mu.Lock()
	k := s.keys[digest(testRaw)]
	past := now.now().Add(-time.Second)
	k.Expires = &past
	s.keys[digest(testRaw)] = k
	s.mu.Unlock()
	if _, err := h.ExchangeCLICode(context.Background(), expired.Code); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("expired parent: %v", err)
	}
	s.deleteKey(digest(testRaw))
	if _, err := h.ExchangeCLICode(context.Background(), gone.Code); !errors.Is(err, ErrInvalidCLICode) {
		t.Fatalf("deleted parent: %v", err)
	}
}

// temporaryKey exchanges a fresh code of the fixture's (unscoped) key.
func temporaryKey(t *testing.T, h *Handler, s *keyStore) APIKey {
	t.Helper()
	s.mu.Lock()
	k := s.keys[digest(testRaw)]
	k.Tags = nil
	s.keys[digest(testRaw)] = k
	s.mu.Unlock()
	grant, err := h.AuthorizeCLI(parentContext(t, h), "")
	if err != nil {
		t.Fatal(err)
	}
	key, err := h.ExchangeCLICode(context.Background(), grant.Code)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// manage calls the api-keys route with the fixture's personal key.
func manage(h *Handler, method, path, body string) (int, string) {
	r := httptest.NewRequest(method, Prefix+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testRaw)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// Deleting or rescoping the parent applies to its cached temporary key at
// once, also when deleting the temporary keys failed afterwards.
func TestParentChangesClearCachedTemporaryKeys(t *testing.T) {
	for _, c := range []struct{ name, method, body string }{
		{"delete", "DELETE", ""},
		{"rescope", "PATCH", `{"tags":["live"],"exclude_public":false}`},
	} {
		for _, failing := range []bool{false, true} {
			h, s, _ := cliFixture(t)
			key := temporaryKey(t, h, s)
			if code, _ := bearerRequest(h, key.Key, true); code != 200 {
				t.Fatalf("%s: temporary key: %d", c.name, code)
			}
			if failing {
				s.childErr = errors.New("storage down")
			}
			finds := s.finds.Load()
			code, body := manage(h, c.method, "api-keys/k1", c.body)
			if failing && code != 503 || !failing && code != 200 {
				t.Fatalf("%s (failing %v): %d %s", c.name, failing, code, body)
			}
			got, _ := bearerRequest(h, key.Key, true)
			if s.finds.Load() == finds {
				t.Fatalf("%s (failing %v): cached authentication reused", c.name, failing)
			}
			if !failing && got != 401 {
				t.Fatalf("%s: temporary key after the change: %d", c.name, got)
			}
		}
	}
}

func TestTemporaryKeyScopeIsFixed(t *testing.T) {
	h, s, _ := cliFixture(t)
	key := temporaryKey(t, h, s)
	if code, body := manage(h, "PATCH", "api-keys/"+key.ID, `{"tags":[],"exclude_public":false}`); code != 400 || !strings.Contains(body, "TEMPORARY_TOKEN_SCOPE_FIXED") {
		t.Fatalf("rescope a temporary key: %d %s", code, body)
	}
	if stored, _ := s.GetAPIKey(context.Background(), "u1", key.ID); stored.ID == "" {
		t.Fatal("temporary key deleted")
	}
}

// Requests refused after authentication do not extend a temporary key.
func TestRefusedRequestsDoNotExtend(t *testing.T) {
	h, s, now := cliFixture(t)
	key := temporaryKey(t, h, s)
	now.add(10 * time.Minute)
	r := httptest.NewRequest("GET", Prefix+"me", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("session route: %d", w.Code)
	}
	// Authentication alone, without TouchAPIKey, writes nothing either.
	r = httptest.NewRequest("POST", "/v1/repo/read", nil)
	r.Header.Set("Authorization", "Bearer "+key.Key)
	if _, ok := h.AuthorizeAPIKeyForQuery(httptest.NewRecorder(), r); !ok {
		t.Fatal("query authentication")
	}
	if _, ok := h.AuthorizeAPIKey(httptest.NewRecorder(), r); !ok {
		t.Fatal("live authentication")
	}
	if n := s.extends.Load(); n != 0 {
		t.Fatalf("refused or unconfirmed uses wrote %d extensions", n)
	}
	h.TouchAPIKey(context.Background(), "Bearer "+key.Key)
	if n := s.extends.Load(); n != 1 {
		t.Fatalf("admitted use: %d extensions", n)
	}
}

// A confirmation that read a temporary key before it was extended does not
// shorten the cached expiry.
func TestCacheKeepsTheLaterTemporaryExpiry(t *testing.T) {
	c := &queryAuthCache{}
	early, late := time.Now().Add(time.Hour), time.Now().Add(3*time.Hour)
	key := APIKey{ID: "t1", Temporary: true, Expires: &early}
	at := time.Now()
	c.store("k:x", queryGrant{key: key}, at)
	c.extend("k:x", late)
	c.store("k:x", queryGrant{key: key}, at.Add(time.Second)) // read before the extension
	if got, _ := c.key("k:x"); !got.Expires.Equal(late) {
		t.Fatalf("cached expiry %v, want %v", got.Expires, late)
	}
	// An ordinary key's expiry is replaced as read.
	plain := APIKey{ID: "p1", Expires: &late}
	c.store("k:y", queryGrant{key: plain}, at)
	plain.Expires = &early
	c.store("k:y", queryGrant{key: plain}, at.Add(time.Second))
	if got, _ := c.key("k:y"); !got.Expires.Equal(early) {
		t.Fatalf("ordinary key expiry %v", got.Expires)
	}
}
