package sso

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
)

// authStore answers only the lookups authentication makes and counts them.
type authStore struct {
	Store
	mu           sync.Mutex
	keys         map[string]APIKey
	sessions     map[string]Session
	users        map[string]User
	admins       []string
	fail         error
	delay        time.Duration
	finds        atomic.Int64
	sessionsRead atomic.Int64
}

func (s *authStore) FindAPIKey(ctx context.Context, hash string) (APIKey, error) {
	s.finds.Add(1)
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return APIKey{}, s.fail
	}
	k, ok := s.keys[hash]
	if !ok {
		return APIKey{}, ErrNotFound
	}
	return k, nil
}
func (s *authStore) GetSession(_ context.Context, id string) (Session, error) {
	s.sessionsRead.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return v, nil
}
func (s *authStore) GetUser(_ context.Context, id string) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}
func (s *authStore) GetAccess(context.Context) (AccessControl, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return AccessControl{ID: accessID, Revision: 1, AdminIDs: append([]string{"admin"}, s.admins...)}, nil
}
func (s *authStore) deleteKey(hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.keys, hash)
}

const testRaw = "sgk_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"

// clock is a test time that background confirmations may read concurrently.
type clock struct{ ns atomic.Int64 }

func (c *clock) now() time.Time      { return time.Unix(0, c.ns.Load()) }
func (c *clock) add(d time.Duration) { c.ns.Add(int64(d)) }

func authFixture(t *testing.T) (*Handler, *authStore, *clock) {
	t.Helper()
	if len(testRaw) != 47 {
		t.Fatal("token length")
	}
	expires := time.Now().Add(time.Hour)
	s := &authStore{keys: map[string]APIKey{digest(testRaw): {ID: "k1", UserID: "u1", Hash: digest(testRaw), Expires: &expires}}, users: map[string]User{"u1": {ID: "u1", Enabled: true}}, sessions: map[string]Session{}}
	h := &Handler{store: s, Settings: openRegistration(t)}
	c := &clock{}
	c.ns.Store(time.Now().UnixNano())
	h.queryCache().now = c.now
	return h, s, c
}

func tokenRequest(h *Handler, query bool) (int, *http.Request) {
	r := httptest.NewRequest("POST", "/v1/repo/read", nil)
	r.Header.Set("Authorization", "Bearer "+testRaw)
	w := httptest.NewRecorder()
	var ok bool
	if query {
		r, ok = h.AuthorizeAPIKeyForQuery(w, r)
	} else {
		r, ok = h.AuthorizeAPIKey(w, r)
	}
	if ok {
		return 200, r
	}
	return w.Code, r
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

func TestRetrievalAuthenticationIsReusedAndManagementIsLive(t *testing.T) {
	h, s, _ := authFixture(t)
	for i := 0; i < 3; i++ {
		if code, r := tokenRequest(h, true); code != 200 || identity.Actor(r.Context()) != "api-key:u1:k1" {
			t.Fatalf("query %d: %d", i, code)
		}
	}
	if n := s.finds.Load(); n != 1 {
		t.Fatalf("query lookups %d, want 1", n)
	}
	for i := 0; i < 2; i++ {
		if code, _ := tokenRequest(h, false); code != 200 {
			t.Fatalf("live: %d", code)
		}
	}
	if n := s.finds.Load(); n != 3 {
		t.Fatalf("live lookups %d, want 3", n)
	}
}

func TestUsedEntriesAreConfirmedInTheBackgroundAndRevocationApplies(t *testing.T) {
	h, s, now := authFixture(t)
	tokenRequest(h, true)
	now.add(30 * time.Second)
	tokenRequest(h, true)
	if s.finds.Load() != 1 {
		t.Fatal("confirmed before refresh time")
	}
	// Used after 45 s: answered at once, confirmed in the background, and the
	// confirmation starts a new minute.
	now.add(20 * time.Second)
	if code, _ := tokenRequest(h, true); code != 200 {
		t.Fatalf("refresh-time request: %d", code)
	}
	eventually(t, func() bool { return s.finds.Load() == 2 })
	now.add(40 * time.Second) // 90 s after the first lookup, 40 s after the confirmation
	eventually(t, func() bool {
		h.queryAuth.mu.Lock()
		defer h.queryAuth.mu.Unlock()
		e := h.queryAuth.entries["k:"+digest(testRaw)]
		return e != nil && !e.Value.(*queryAuthEntry).refreshing
	})
	if code, _ := tokenRequest(h, true); code != 200 || s.finds.Load() != 2 {
		t.Fatalf("after confirmation: %d, lookups %d", code, s.finds.Load())
	}
	// Deleted elsewhere: the next background confirmation drops it.
	s.deleteKey(digest(testRaw))
	now.add(10 * time.Second)
	tokenRequest(h, true)
	eventually(t, func() bool { return s.finds.Load() == 3 })
	eventually(t, func() bool { code, _ := tokenRequest(h, true); return code == 401 })
}

func TestUnusedEntriesExpireAndFailuresAreNotKept(t *testing.T) {
	h, s, now := authFixture(t)
	tokenRequest(h, true)
	now.add(61 * time.Second)
	s.mu.Lock()
	s.fail = errors.New("storage down")
	s.mu.Unlock()
	if code, _ := tokenRequest(h, true); code != 503 {
		t.Fatalf("expired entry with storage down: %d", code)
	}
	s.mu.Lock()
	s.fail = nil
	s.mu.Unlock()
	if code, _ := tokenRequest(h, true); code != 200 || s.finds.Load() != 3 {
		t.Fatalf("after recovery: %d, lookups %d", code, s.finds.Load())
	}
	s.deleteKey(digest(testRaw))
	h.clearQueryAuth()
	for i := 0; i < 2; i++ {
		if code, _ := tokenRequest(h, true); code != 401 {
			t.Fatalf("deleted: %d", code)
		}
	}
	if s.finds.Load() != 5 {
		t.Fatalf("rejections are looked up every time: %d", s.finds.Load())
	}
}

func TestStorageFailureDuringConfirmationKeepsTheEntryUntilItExpires(t *testing.T) {
	h, s, now := authFixture(t)
	tokenRequest(h, true)
	s.mu.Lock()
	s.fail = errors.New("storage down")
	s.mu.Unlock()
	now.add(50 * time.Second)
	tokenRequest(h, true)
	eventually(t, func() bool { return s.finds.Load() == 2 })
	eventually(t, func() bool {
		h.queryAuth.mu.Lock()
		defer h.queryAuth.mu.Unlock()
		e := h.queryAuth.entries["k:"+digest(testRaw)]
		return e != nil && !e.Value.(*queryAuthEntry).refreshing
	})
	now.add(5 * time.Second)
	if code, _ := tokenRequest(h, true); code != 200 {
		t.Fatalf("within the minute: %d", code)
	}
	now.add(10 * time.Second)
	if code, _ := tokenRequest(h, true); code != 503 {
		t.Fatalf("past the minute: %d", code)
	}
}

func TestExpiredTokenIsRefusedFromCache(t *testing.T) {
	h, s, _ := authFixture(t)
	soon := time.Now().Add(50 * time.Millisecond)
	s.mu.Lock()
	k := s.keys[digest(testRaw)]
	k.Expires = &soon
	s.keys[digest(testRaw)] = k
	s.mu.Unlock()
	if code, _ := tokenRequest(h, true); code != 200 {
		t.Fatalf("valid: %d", code)
	}
	time.Sleep(60 * time.Millisecond)
	if code, _ := tokenRequest(h, true); code != 401 {
		t.Fatalf("expired: %d", code)
	}
}

func TestConcurrentMissesShareOneLookup(t *testing.T) {
	h, s, _ := authFixture(t)
	s.delay = 50 * time.Millisecond
	var wg sync.WaitGroup
	codes := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := tokenRequest(h, true)
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != 200 {
			t.Fatalf("code %d", c)
		}
	}
	if n := s.finds.Load(); n != 1 {
		t.Fatalf("lookups %d, want 1", n)
	}
}

// A lookup that started before a local change must not store what it read.
func TestClearDuringLookupIsNotUndone(t *testing.T) {
	h, s, _ := authFixture(t)
	s.delay = 50 * time.Millisecond
	done := make(chan struct{})
	go func() { tokenRequest(h, true); close(done) }()
	time.Sleep(10 * time.Millisecond)
	h.clearQueryAuth()
	<-done
	s.delay = 0
	tokenRequest(h, true)
	if n := s.finds.Load(); n != 2 {
		t.Fatalf("lookups %d, want 2", n)
	}
}

func TestAdminRoleAndScopeComeFromTheCachedGrant(t *testing.T) {
	h, s, _ := authFixture(t)
	s.mu.Lock()
	s.admins = []string{"u1"}
	k := s.keys[digest(testRaw)]
	k.Tags = []string{"live"}
	s.keys[digest(testRaw)] = k
	s.mu.Unlock()
	for i := 0; i < 2; i++ {
		_, r := tokenRequest(h, true)
		if !identity.IsAdmin(r.Context()) || !identity.TokenOwnerAdmin(r.Context()) {
			t.Fatal("administrator token")
		}
		if sc, ok := identity.TokenScope(r.Context()); !ok || !sc.Restricts() {
			t.Fatal("token scope")
		}
	}
}

func TestSessionRetrievalReuseKeepsCSRF(t *testing.T) {
	h, s, _ := authFixture(t)
	s.sessions[digest("cookie-value")] = Session{ID: digest("cookie-value"), UserID: "u1", CSRF: "csrf", Expires: time.Now().Add(time.Hour)}
	request := func(method string) int {
		r := httptest.NewRequest(method, "/api/search", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "cookie-value"})
		w := httptest.NewRecorder()
		r, ok := h.AuthorizeForQuery(w, r)
		if ok {
			if identity.Actor(r.Context()) != "sso:u1" {
				t.Fatal(identity.Actor(r.Context()))
			}
			return 200
		}
		return w.Code
	}
	if request("GET") != 200 || request("GET") != 200 {
		t.Fatal("session read")
	}
	if n := s.sessionsRead.Load(); n != 1 {
		t.Fatalf("session lookups %d", n)
	}
	if code := request("POST"); code != 403 {
		t.Fatalf("POST without CSRF: %d", code)
	}
	delete(s.sessions, digest("cookie-value"))
	h.clearQueryAuth()
	if code := request("GET"); code != 401 {
		t.Fatalf("logged out: %d", code)
	}
}

func TestRecheckConfirmsAgainstStorage(t *testing.T) {
	h, s, _ := authFixture(t)
	tokenRequest(h, true)
	if _, err := h.RecheckAPIKey(context.Background(), "Bearer "+testRaw); err != nil {
		t.Fatal(err)
	}
	s.deleteKey(digest(testRaw))
	if _, err := h.RecheckAPIKey(context.Background(), "Bearer "+testRaw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
	if code, _ := tokenRequest(h, true); code != 401 {
		t.Fatalf("recheck dropped the entry: %d", code)
	}
}

func TestRecheckRebuildsRoleAndScope(t *testing.T) {
	h, s, _ := authFixture(t)
	s.mu.Lock()
	s.admins = []string{"u1"}
	s.mu.Unlock()
	_, r := tokenRequest(h, true)
	if !identity.IsAdmin(r.Context()) {
		t.Fatal("cached administrator")
	}
	s.mu.Lock()
	s.admins = nil
	k := s.keys[digest(testRaw)]
	k.Tags = []string{"live"}
	s.keys[digest(testRaw)] = k
	s.mu.Unlock()
	ctx, err := h.RecheckAPIKey(r.Context(), "Bearer "+testRaw)
	if err != nil {
		t.Fatal(err)
	}
	if identity.IsAdmin(ctx) || identity.TokenOwnerAdmin(ctx) {
		t.Fatal("demotion not applied")
	}
	if sc, _ := identity.TokenScope(ctx); !sc.Restricts() {
		t.Fatal("narrowed scope not applied")
	}
}

func TestCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := &queryAuthCache{}
	now := time.Now()
	for i := 0; i <= queryAuthMaxEntries; i++ {
		c.store(fmt.Sprint(i), queryGrant{}, now)
	}
	if c.lru.Len() != queryAuthMaxEntries || c.entries["0"] != nil || c.entries[fmt.Sprint(queryAuthMaxEntries)] == nil {
		t.Fatalf("entries %d", c.lru.Len())
	}
	// An older answer does not replace a newer confirmation.
	c.store("1", queryGrant{token: true}, now.Add(-time.Second))
	if c.entries["1"].Value.(*queryAuthEntry).grant.token {
		t.Fatal("older lookup replaced a newer one")
	}
}

func TestLoadPanicReleasesWaiters(t *testing.T) {
	c := &queryAuthCache{}
	func() {
		defer func() { _ = recover() }()
		_, _ = c.get(context.Background(), "x", func(context.Context) (queryGrant, error) { panic("store bug") })
	}()
	if _, err := c.get(context.Background(), "x", func(context.Context) (queryGrant, error) { return queryGrant{}, nil }); err != nil {
		t.Fatalf("after panic: %v", err)
	}
}

func TestFailingConfirmationIsNotRetriedInTheBackground(t *testing.T) {
	h, s, now := authFixture(t)
	tokenRequest(h, true)
	s.mu.Lock()
	s.fail = errors.New("connection refused")
	s.mu.Unlock()
	now.add(46 * time.Second)
	tokenRequest(h, true)
	eventually(t, func() bool {
		h.queryAuth.mu.Lock()
		defer h.queryAuth.mu.Unlock()
		e := h.queryAuth.entries["k:"+digest(testRaw)].Value.(*queryAuthEntry)
		return e.refreshFailed && !e.refreshing
	})
	for i := 0; i < 20; i++ {
		if code, _ := tokenRequest(h, true); code != 200 {
			t.Fatalf("within the minute: %d", code)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if n := s.finds.Load(); n != 2 {
		t.Fatalf("background retries against failing storage: %d lookups", n)
	}
}

func TestBackgroundConfirmationsAreBounded(t *testing.T) {
	c := &queryAuthCache{}
	release := make(chan struct{})
	var running atomic.Int64
	load := func(context.Context) (queryGrant, error) {
		running.Add(1)
		<-release
		return queryGrant{}, nil
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		c.store(fmt.Sprint(i), queryGrant{}, now.Add(-50*time.Second))
	}
	for i := 0; i < 20; i++ {
		_, _ = c.get(context.Background(), fmt.Sprint(i), load)
	}
	eventually(t, func() bool { return running.Load() == queryAuthRefreshers })
	time.Sleep(20 * time.Millisecond)
	if n := running.Load(); n != queryAuthRefreshers {
		t.Fatalf("%d background confirmations", n)
	}
	close(release)
}

func TestSessionExpiryAndStorageFailures(t *testing.T) {
	h, s, _ := authFixture(t)
	s.sessions[digest("v")] = Session{ID: digest("v"), UserID: "u1", Expires: time.Now().Add(50 * time.Millisecond)}
	get := func() int {
		r := httptest.NewRequest("GET", "/v1/repos", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "v"})
		w := httptest.NewRecorder()
		if _, ok := h.AuthorizeForQuery(w, r); ok {
			return 200
		}
		return w.Code
	}
	if get() != 200 {
		t.Fatal("session")
	}
	time.Sleep(60 * time.Millisecond)
	if code := get(); code != 401 {
		t.Fatalf("expired while cached: %d", code)
	}
	h.clearQueryAuth()
	s.mu.Lock()
	s.fail = errors.New("down")
	s.mu.Unlock()
	if _, _, err := h.tokenSession(func() *http.Request {
		r := httptest.NewRequest("GET", "/auth/me", nil)
		r.Header.Set("Authorization", "Bearer "+testRaw)
		return r
	}()); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("token session with storage down: %v", err)
	}
	if code, _ := tokenRequest(h, true); code != 503 {
		t.Fatalf("query with storage down: %d", code)
	}
}

// A failed background confirmation does not mark an entry that a newer live
// lookup confirmed meanwhile.
func TestStaleFailedConfirmationKeepsANewerEntry(t *testing.T) {
	c := &queryAuthCache{}
	now := time.Now()
	c.now = func() time.Time { return now }
	c.store("x", queryGrant{}, now.Add(-50*time.Second))
	started := make(chan struct{})
	release := make(chan struct{})
	_, _ = c.get(context.Background(), "x", func(context.Context) (queryGrant, error) {
		close(started)
		<-release
		return queryGrant{}, errAuthStorageUnavailable
	})
	<-started
	c.mu.Lock()
	c.store("x", queryGrant{token: true}, now.Add(time.Second))
	c.mu.Unlock()
	close(release)
	eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.entries["x"].Value.(*queryAuthEntry).refreshing
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries["x"].Value.(*queryAuthEntry); e.refreshFailed || !e.grant.token {
		t.Fatalf("newer entry changed: %+v", e)
	}
}

// openRegistration admits non-administrators (community sites close
// registration by default).
func openRegistration(t *testing.T) *sitesettings.Service {
	t.Helper()
	settings, err := sitesettings.New(context.Background(), sitesettings.NewMemoryStore(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = settings.Update(context.Background(), sitesettings.AccessName, settings.Snapshot().Access.Revision, []byte(`{"public_read":true,"allow_registration":true}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	return settings
}
