package sso

import (
	"container/list"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
)

// Retrieval requests (search, read, list, diff, refs and the like, over HTTP
// or MCP) reuse a recent authentication instead of reading the token or
// session, the user and the site roles from storage on every call. Website
// pages, management routes and MCP management tools keep the live lookup.
//
// An entry is trusted for queryAuthTTL after storage last confirmed it. Used
// again after queryAuthRefreshAfter, it is confirmed again in the background
// while the request goes ahead, so a caller that keeps querying never waits;
// a deleted token, a disabled user or a changed role reaches every instance
// within queryAuthTTL. Changes made on this instance clear its entries at once.
const (
	queryAuthTTL          = 60 * time.Second
	queryAuthRefreshAfter = 45 * time.Second
	queryAuthMaxEntries   = 10000
	queryAuthLoadTimeout  = 5 * time.Second
	// At most this many background confirmations run at once per instance; a
	// used entry finding none free simply waits for a later use.
	queryAuthRefreshers = 4
)

// queryGrant is what one successful authentication established.
type queryGrant struct {
	session Session
	user    User // Role is set
	key     APIKey
	token   bool
}

type queryAuthEntry struct {
	id         string
	grant      queryGrant
	checked    time.Time
	refreshing bool
	// refreshFailed: a background confirmation could not reach storage; the
	// entry is not confirmed in the background again and expires on time.
	refreshFailed bool
}

type queryAuthFlight struct {
	done  chan struct{}
	grant queryGrant
	err   error
}

type queryAuthCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     list.List
	flights map[string]*queryAuthFlight
	// generation changes on every clear, so a lookup that started before a
	// local change cannot store what it read.
	generation uint64
	now        func() time.Time
	refreshers chan struct{}
}

func (c *queryAuthCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// clear drops every entry; call it after a local change to tokens, users,
// roles or sessions.
func (c *queryAuthCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries, c.flights = nil, nil
	c.lru.Init()
	c.generation++
}

// store records what storage answered at at. A lookup that started before
// the entry's current confirmation does not replace it.
func (c *queryAuthCache) store(id string, g queryGrant, at time.Time) {
	if c.entries == nil {
		c.entries = map[string]*list.Element{}
	}
	if el := c.entries[id]; el != nil {
		e := el.Value.(*queryAuthEntry)
		if !at.Before(e.checked) {
			// A lookup that started before a temporary key was extended
			// read the older expiry; keep the later one.
			if old := e.grant.key; old.Temporary && old.ID == g.key.ID && old.Expires != nil && (g.key.Expires == nil || old.Expires.After(*g.key.Expires)) {
				g.key.Expires = old.Expires
			}
			e.grant, e.checked, e.refreshFailed = g, at, false
		}
		e.refreshing = false
		c.lru.MoveToFront(el)
		return
	}
	c.entries[id] = c.lru.PushFront(&queryAuthEntry{id: id, grant: g, checked: at})
	for c.lru.Len() > queryAuthMaxEntries {
		c.remove(c.lru.Back())
	}
}

// key returns the cached key of id without loading it.
func (c *queryAuthCache) key(id string) (APIKey, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.entries[id]; el != nil {
		return el.Value.(*queryAuthEntry).grant.key, true
	}
	return APIKey{}, false
}

// extend records a temporary key's new expiry in its cached grant, so the
// next uses neither see the old expiry nor extend again.
func (c *queryAuthCache) extend(id string, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.entries[id]; el != nil {
		e := el.Value.(*queryAuthEntry)
		e.grant.key.Expires = &expires
	}
}

func (c *queryAuthCache) remove(el *list.Element) {
	delete(c.entries, el.Value.(*queryAuthEntry).id)
	c.lru.Remove(el)
}

// get returns the grant for id, loading it at most once at a time. Only
// successes are kept. load must apply its own deadline.
func (c *queryAuthCache) get(ctx context.Context, id string, load func(context.Context) (queryGrant, error)) (queryGrant, error) {
	now := c.clock()
	c.mu.Lock()
	if el := c.entries[id]; el != nil {
		e := el.Value.(*queryAuthEntry)
		if age := now.Sub(e.checked); age >= 0 && age < queryAuthTTL {
			if age >= queryAuthRefreshAfter && !e.refreshing && !e.refreshFailed && c.takeRefresher() {
				e.refreshing = true
				go c.refresh(id, c.generation, load)
			}
			c.lru.MoveToFront(el)
			g := e.grant
			c.mu.Unlock()
			return g, nil
		}
		c.remove(el)
	}
	if f := c.flights[id]; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return f.grant, f.err
		case <-ctx.Done():
			return queryGrant{}, ctx.Err()
		}
	}
	if c.flights == nil {
		c.flights = map[string]*queryAuthFlight{}
	}
	f := &queryAuthFlight{done: make(chan struct{})}
	c.flights[id] = f
	generation := c.generation
	c.mu.Unlock()

	// Waiting callers share this lookup: one caller's cancellation must not
	// fail the others. Waiters are released even if load panics.
	f.err = errAuthStorageUnavailable
	defer func() {
		c.mu.Lock()
		if c.flights[id] == f {
			delete(c.flights, id)
		}
		if f.err == nil && c.generation == generation {
			c.store(id, f.grant, now)
		}
		c.mu.Unlock()
		close(f.done)
	}()
	f.grant, f.err = load(context.WithoutCancel(ctx))
	return f.grant, f.err
}

func (c *queryAuthCache) takeRefresher() bool {
	if c.refreshers == nil {
		c.refreshers = make(chan struct{}, queryAuthRefreshers)
	}
	select {
	case c.refreshers <- struct{}{}:
		return true
	default:
		return false
	}
}

// refresh confirms an entry in the background. A rejection removes it; a
// storage failure keeps it until it expires.
func (c *queryAuthCache) refresh(id string, generation uint64, load func(context.Context) (queryGrant, error)) {
	started := c.clock()
	grant, err := queryGrant{}, errAuthStorageUnavailable
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		<-c.refreshers
		el := c.entries[id]
		if el == nil || c.generation != generation {
			return
		}
		e := el.Value.(*queryAuthEntry)
		switch {
		case err == nil:
			c.store(id, grant, started)
		case errors.Is(err, ErrNotFound):
			c.remove(el)
		default:
			// No retry storm against failing storage: the entry expires on
			// time and the next use then looks up synchronously. A newer
			// confirmation that landed meanwhile keeps its own state.
			e.refreshing = false
			if !started.Before(e.checked) {
				e.refreshFailed = true
			}
		}
	}()
	grant, err = load(context.Background())
}

func (h *Handler) queryCache() *queryAuthCache {
	h.queryAuthOnce.Do(func() { h.queryAuth = &queryAuthCache{} })
	return h.queryAuth
}

// clearQueryAuth makes a local change to tokens, users, roles or sessions
// apply to retrieval requests on this instance at once.
func (h *Handler) clearQueryAuth() { h.queryCache().clear() }

// loadAPIKey authenticates a token hash against storage. ErrNotFound means
// the token is not valid; other errors mean storage could not answer.
func (h *Handler) loadAPIKey(ctx context.Context, hash string) (queryGrant, error) {
	store, ok := h.store.(APIKeyLookup)
	if !ok {
		return queryGrant{}, errAuthStorageUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, queryAuthLoadTimeout)
	defer cancel()
	key, err := store.FindAPIKey(ctx, hash)
	if err != nil {
		return queryGrant{}, err
	}
	if !validKey(key, hash, h.clock()) {
		return queryGrant{}, ErrNotFound
	}
	user, err := h.store.GetUser(ctx, key.UserID)
	if err != nil {
		return queryGrant{}, err
	}
	if !user.Enabled {
		return queryGrant{}, ErrNotFound
	}
	access, err := readAccess(ctx, h.store)
	if err != nil {
		return queryGrant{}, errAuthStorageUnavailable
	}
	user.Role = access.role(user.ID)
	if !h.admitted(user) {
		return queryGrant{}, ErrRegistrationClosed
	}
	return queryGrant{user: user, key: key, token: true}, nil
}

// loadSession authenticates one session cookie value against storage.
func (h *Handler) loadSession(ctx context.Context, value string) (queryGrant, error) {
	ctx, cancel := context.WithTimeout(ctx, queryAuthLoadTimeout)
	defer cancel()
	s, err := h.store.GetSession(ctx, digest(value))
	if errors.Is(err, ErrNotFound) {
		return queryGrant{}, errSessionMissing
	}
	if err != nil {
		return queryGrant{}, err
	}
	if !s.Expires.After(time.Now()) {
		return queryGrant{}, errSessionMissing
	}
	user, err := h.store.GetUser(ctx, s.UserID)
	if err != nil {
		return queryGrant{}, err
	}
	if !user.Enabled {
		return queryGrant{}, ErrNotFound
	}
	access, err := readAccess(ctx, h.store)
	if err != nil {
		return queryGrant{}, errAuthStorageUnavailable
	}
	user.Role = access.role(user.ID)
	if !h.admitted(user) {
		// While registration is closed only administrators keep their sessions.
		return queryGrant{}, ErrNotFound
	}
	return queryGrant{session: s, user: user}, nil
}

// AuthorizeAPIKeyForQuery is AuthorizeAPIKey for retrieval requests: it may
// reuse an authentication up to queryAuthTTL old (see queryAuthTTL).
func (h *Handler) AuthorizeAPIKeyForQuery(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	raw, ok := bearerAPIKey(r)
	if !ok {
		fail(w, 401, "AUTHENTICATION_REQUIRED")
		return r, false
	}
	hash := digest(raw)
	g, err := h.queryCache().get(r.Context(), "k:"+hash, func(ctx context.Context) (queryGrant, error) { return h.loadAPIKey(ctx, hash) })
	if err == nil && !validKey(g.key, hash, h.clock()) {
		err = ErrNotFound // expired since it was cached
	}
	if err != nil {
		h.authError(w, err)
		return r, false
	}
	return r.WithContext(apiKeyIdentity(r.Context(), g.user, g.key)), true
}

// AuthorizeForQuery is Authorize(w, r, false) for retrieval requests with a
// browser session: it may reuse an authentication up to queryAuthTTL old.
func (h *Handler) AuthorizeForQuery(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	values := sessionValues(r)
	if len(values) == 0 {
		h.authError(w, ErrNotFound)
		return r, false
	}
	var g queryGrant
	err := ErrNotFound
	for _, v := range values {
		value := v
		g, err = h.queryCache().get(r.Context(), "s:"+digest(value), func(ctx context.Context) (queryGrant, error) { return h.loadSession(ctx, value) })
		if err == nil && !g.session.Expires.After(time.Now()) {
			err = errSessionMissing // expired since it was cached
		}
		// Like the live lookup, only a missing or expired session tries the
		// next cookie value; a user that cannot sign in stops here.
		if !errors.Is(err, errSessionMissing) {
			break
		}
	}
	if err != nil {
		h.authError(w, err)
		return r, false
	}
	read, admin := h.rights(g.user)
	if !read {
		fail(w, 403, "ACCESS_DENIED")
		return r, false
	}
	if r.Method != "GET" && r.Method != "HEAD" && !h.csrf(r, g.session) {
		fail(w, 403, "CSRF_REQUIRED")
		return r, false
	}
	ctx := identity.WithActor(r.Context(), "sso:"+g.user.ID)
	if admin {
		ctx = identity.WithAdmin(ctx)
	}
	return r.WithContext(ctx), true
}

// RecheckAPIKey authenticates a token against storage again, for an action
// that changes something after a retrieval-request authentication (the MCP
// prepare tool). It returns ctx with the identity rebuilt from that lookup:
// the current role and scope replace those of the reused authentication.
func (h *Handler) RecheckAPIKey(ctx context.Context, authorization string) (context.Context, error) {
	raw, ok := apiKeyFromHeader(authorization)
	if !ok {
		return ctx, ErrNotFound
	}
	g, err := h.confirmAPIKey(ctx, digest(raw))
	if err != nil {
		return ctx, err
	}
	return apiKeyIdentity(ctx, g.user, g.key), nil
}

// confirmAPIKey is the live lookup; it also refreshes or drops the cached
// entry, so retrieval requests see what storage just answered.
func (h *Handler) confirmAPIKey(ctx context.Context, hash string) (queryGrant, error) {
	return h.queryCache().confirm("k:"+hash, func() (queryGrant, error) { return h.loadAPIKey(ctx, hash) })
}

// confirmSession is the live lookup of one session cookie value (see
// confirmAPIKey).
func (h *Handler) confirmSession(ctx context.Context, value string) (queryGrant, error) {
	return h.queryCache().confirm("s:"+digest(value), func() (queryGrant, error) { return h.loadSession(ctx, value) })
}

// confirm runs a live lookup for id and keeps the cache in line with it: a
// success replaces the entry, a rejection removes it.
func (c *queryAuthCache) confirm(id string, load func() (queryGrant, error)) (queryGrant, error) {
	c.mu.Lock()
	generation, started := c.generation, c.clock()
	c.mu.Unlock()
	g, err := load()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil && c.generation == generation {
		c.store(id, g, started)
	} else if el := c.entries[id]; el != nil && errors.Is(err, ErrNotFound) {
		c.remove(el)
	}
	return g, err
}

var errAuthStorageUnavailable = errors.New("auth storage unavailable")

// errSessionMissing: this cookie value names no live session (absent or
// expired); another value may. It is an ErrNotFound.
var errSessionMissing = fmt.Errorf("session missing: %w", ErrNotFound)

func validKey(key APIKey, hash string, now time.Time) bool {
	return key.ID != "" && key.UserID != "" && subtle.ConstantTimeCompare([]byte(hash), []byte(key.Hash)) == 1 && (key.Expires == nil || key.Expires.After(now))
}

func bearerAPIKey(r *http.Request) (string, bool) {
	return apiKeyFromHeader(r.Header.Get("Authorization"))
}

func apiKeyFromHeader(header string) (string, bool) {
	raw := strings.TrimPrefix(header, "Bearer ")
	if !strings.HasPrefix(header, "Bearer sgk_") || len(raw) != 47 || strings.ContainsAny(raw, " \t\r\n") {
		return "", false
	}
	return raw, true
}

// apiKeyIdentity is the request identity of a token acting as its owner. It
// replaces any administrator markers, scope and read-only marker already in
// ctx, so a fresh lookup can narrow an identity built from an earlier one.
func apiKeyIdentity(ctx context.Context, user User, key APIKey) context.Context {
	next := identity.WithoutAdmin(identity.WithActor(ctx, "api-key:"+user.ID+":"+key.ID))
	// The zero scope narrows nothing.
	next = identity.WithScope(next, key.Scope())
	next = identity.WithReadOnlyToken(next, key.ReadOnly)
	if user.Role == roleAdmin && !key.ReadOnly {
		// The token acts as its owner: an administrator's token administers.
		next = identity.WithAdmin(identity.WithTokenOwnerAdmin(next))
	}
	return next
}
