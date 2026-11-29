package sso

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/sqlstore"
)

type SQLStore struct{ DB *sqlstore.DB }

func sqlAuth(e error) error {
	if errors.Is(e, sqlstore.Missing) {
		return ErrNotFound
	}
	return e
}
func (s *SQLStore) EnsureIndexes(context.Context) error { return nil }
func (s *SQLStore) put(ctx context.Context, ns, id string, v any) error {
	return s.DB.Write(ctx, func(t *sqlstore.Tx) error { return t.Put(ns, id, v) })
}
func (s *SQLStore) PutFlow(ctx context.Context, f Flow) error { return s.put(ctx, "flows", f.ID, f) }
func (s *SQLStore) ConsumeFlow(ctx context.Context, id, binding string, now time.Time) (Flow, error) {
	var f Flow
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		if e := t.Get("flows", id, &f); e != nil {
			return sqlAuth(e)
		}
		if f.Binding != binding || !f.Expires.After(now) {
			return ErrNotFound
		}
		return t.Delete("flows", id)
	})
	return f, e
}
func (s *SQLStore) UpsertUser(ctx context.Context, u User) (User, error) {
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var old User
		e := t.Get("users", u.ID, &old)
		if e == nil {
			u.Created = old.Created
			u.Enabled = old.Enabled
		} else if !errors.Is(e, sqlstore.Missing) {
			return e
		}
		return t.Put("users", u.ID, u)
	})
	return u, e
}
func (s *SQLStore) GetUser(ctx context.Context, id string) (User, error) {
	var u User
	e := s.DB.Get(ctx, "users", id, &u)
	return u, sqlAuth(e)
}
func (s *SQLStore) PutSession(ctx context.Context, v Session) error {
	return s.put(ctx, "sessions", v.ID, v)
}
func (s *SQLStore) GetSession(ctx context.Context, id string) (Session, error) {
	var v Session
	e := s.DB.Get(ctx, "sessions", id, &v)
	return v, sqlAuth(e)
}
func (s *SQLStore) DeleteSession(ctx context.Context, id string) error {
	return s.DB.Write(ctx, func(t *sqlstore.Tx) error { return t.Delete("sessions", id) })
}
func (s *SQLStore) GetAccess(ctx context.Context) (AccessControl, error) {
	var a AccessControl
	e := s.DB.Get(ctx, "access", accessID, &a)
	return a, sqlAuth(e)
}
func (s *SQLStore) CreateAccess(ctx context.Context, a AccessControl) (bool, error) {
	ok := false
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var old AccessControl
		e := t.Get("access", accessID, &old)
		if e == nil {
			return nil
		}
		if !errors.Is(e, sqlstore.Missing) {
			return e
		}
		ok = true
		return t.Put("access", accessID, a)
	})
	return ok, e
}
func (s *SQLStore) ReplaceAccess(ctx context.Context, rev int64, a AccessControl) (bool, error) {
	ok := false
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var old AccessControl
		if e := t.Get("access", accessID, &old); e != nil {
			return e
		}
		if old.Revision != rev {
			return nil
		}
		ok = true
		return t.Put("access", accessID, a)
	})
	return ok, e
}
func (s *SQLStore) ListUsers(ctx context.Context, q UserQuery, admins []string) ([]User, error) {
	out := []User{}
	after := q.After
	for len(out) < q.Limit {
		rows, e := s.DB.List(ctx, "users", after, 256)
		if e != nil {
			return nil, e
		}
		if len(rows) == 0 {
			break
		}
		for _, b := range rows {
			var u User
			if e = sqlstore.Decode(b, &u); e != nil {
				return nil, e
			}
			after = u.ID
			role := roleUser
			if slices.Contains(admins, u.ID) {
				role = roleAdmin
			}
			if (q.Role == "" || q.Role == role) && (q.Department == "" || q.Department == u.Department) && (q.Q == "" || strings.Contains(strings.ToLower(u.ID+" "+u.Name+" "+u.Email), strings.ToLower(q.Q))) {
				out = append(out, u)
				if len(out) == q.Limit {
					break
				}
			}
		}
	}
	return out, nil
}
func (s *SQLStore) CreateAPIKey(ctx context.Context, k APIKey) error {
	return s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var old APIKey
		e := t.Get("key_hashes", k.Hash, &old)
		if e == nil {
			return errors.New("duplicate API key")
		}
		if !errors.Is(e, sqlstore.Missing) {
			return e
		}
		if e = t.Put("key_hashes", k.Hash, k); e != nil {
			return e
		}
		return t.Put("keys", k.ID, k)
	})
}
func (s *SQLStore) FindAPIKey(ctx context.Context, hash string) (APIKey, error) {
	var k APIKey
	e := s.DB.Get(ctx, "key_hashes", hash, &k)
	return k, sqlAuth(e)
}
func (s *SQLStore) ListAPIKeys(ctx context.Context, owner, after string, limit int) ([]APIKey, error) {
	out := []APIKey{}
	for len(out) < limit {
		rows, e := s.DB.List(ctx, "keys", after, 256)
		if e != nil {
			return nil, e
		}
		if len(rows) == 0 {
			break
		}
		for _, b := range rows {
			var k APIKey
			if e = sqlstore.Decode(b, &k); e != nil {
				return nil, e
			}
			after = k.ID
			if k.UserID == owner {
				out = append(out, k)
				if len(out) == limit {
					break
				}
			}
		}
	}
	return out, nil
}
func (s *SQLStore) DeleteAPIKey(ctx context.Context, owner, id string) (bool, error) {
	ok := false
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var k APIKey
		e := t.Get("keys", id, &k)
		if errors.Is(e, sqlstore.Missing) {
			return nil
		}
		if e != nil {
			return e
		}
		if k.UserID != owner {
			return nil
		}
		ok = true
		if e = t.Delete("key_hashes", k.Hash); e != nil {
			return e
		}
		return t.Delete("keys", id)
	})
	if !ok || e != nil {
		return ok, e
	}
	_, e = s.deleteChildKeys(ctx, owner, id)
	return true, e
}

// keysWhere lists every stored key that match accepts.
func (s *SQLStore) keysWhere(ctx context.Context, match func(APIKey) bool) ([]APIKey, error) {
	var out []APIKey
	for after := ""; ; {
		rows, e := s.DB.List(ctx, "keys", after, 256)
		if e != nil {
			return nil, e
		}
		if len(rows) == 0 {
			return out, nil
		}
		for _, b := range rows {
			var k APIKey
			if e = sqlstore.Decode(b, &k); e != nil {
				return nil, e
			}
			after = k.ID
			if match(k) {
				out = append(out, k)
			}
		}
	}
}

// deleteKey removes both copies of one key; false when it was already gone.
func deleteKey(t *sqlstore.Tx, id string) (bool, error) {
	var k APIKey
	e := t.Get("keys", id, &k)
	if errors.Is(e, sqlstore.Missing) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if e = t.Delete("key_hashes", k.Hash); e != nil {
		return false, e
	}
	return true, t.Delete("keys", id)
}

// deleteChildKeys deletes the temporary keys created from the owner's key id
// and returns how many.
func (s *SQLStore) deleteChildKeys(ctx context.Context, owner, id string) (int, error) {
	children, e := s.keysWhere(ctx, func(k APIKey) bool { return k.UserID == owner && k.ParentID == id })
	if e != nil {
		return 0, e
	}
	n := 0
	for _, c := range children {
		e = s.DB.Write(ctx, func(t *sqlstore.Tx) error {
			deleted, e := deleteKey(t, c.ID)
			if deleted {
				n++
			}
			return e
		})
		if e != nil {
			return n, e
		}
	}
	return n, nil
}

// UpdateAPIKeyScope changes the scope of the owner's key in both copies (by
// ID and by hash) and deletes its temporary keys; false when the key is
// missing, someone else's or temporary.
func (s *SQLStore) UpdateAPIKeyScope(ctx context.Context, owner, id string, tags []string, excludePublic bool) (bool, error) {
	ok := false
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		ok = false
		var k APIKey
		e := t.Get("keys", id, &k)
		if errors.Is(e, sqlstore.Missing) {
			return nil
		}
		if e != nil {
			return e
		}
		if k.UserID != owner || k.Temporary {
			return nil
		}
		k.Tags, k.ExcludePublic = tags, excludePublic
		if len(tags) == 0 {
			k.Tags = nil
		}
		ok = true
		if e = t.Put("key_hashes", k.Hash, k); e != nil {
			return e
		}
		return t.Put("keys", k.ID, k)
	})
	if !ok || e != nil {
		return ok, e
	}
	_, e = s.deleteChildKeys(ctx, owner, id)
	return true, e
}

// RenameScopeTag rewrites every key scope holding from (see APIKeyStore).
// Keys are listed first, then each is rewritten in its own transaction.
func (s *SQLStore) RenameScopeTag(ctx context.Context, from, to string, dropFrom bool) (int, error) {
	holds := func(k APIKey) bool {
		return slices.ContainsFunc(k.Tags, func(tag string) bool { return strings.EqualFold(tag, from) })
	}
	var ids []string
	for after := ""; ; {
		rows, e := s.DB.List(ctx, "keys", after, 256)
		if e != nil {
			return 0, e
		}
		if len(rows) == 0 {
			break
		}
		for _, b := range rows {
			var k APIKey
			if e = sqlstore.Decode(b, &k); e != nil {
				return 0, e
			}
			after = k.ID
			if holds(k) {
				ids = append(ids, k.ID)
			}
		}
	}
	changed := 0
	var parents []APIKey
	for _, id := range ids {
		e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
			var k APIKey
			if e := t.Get("keys", id, &k); e != nil || !holds(k) {
				if errors.Is(e, sqlstore.Missing) {
					return nil
				}
				return e
			}
			if k.Temporary {
				// Deleted, not rescoped; a key already deleted with its
				// parent above is not counted again.
				deleted, e := deleteKey(t, id)
				if deleted {
					changed++
				}
				return e
			}
			k.Tags = RenameScope(k.Tags, from, to, dropFrom)
			if len(k.Tags) == 0 {
				k.Tags = nil
			}
			if e := t.Put("key_hashes", k.Hash, k); e != nil {
				return e
			}
			if e := t.Put("keys", k.ID, k); e != nil {
				return e
			}
			changed++
			parents = append(parents, k)
			return nil
		})
		if e != nil {
			return changed, e
		}
		for _, k := range parents {
			n, e := s.deleteChildKeys(ctx, k.UserID, k.ID)
			changed += n
			if e != nil {
				return changed, e
			}
		}
		parents = parents[:0]
	}
	return changed, nil
}

func (s *SQLStore) GetAPIKey(ctx context.Context, owner, id string) (APIKey, error) {
	var k APIKey
	if e := s.DB.Get(ctx, "keys", id, &k); e != nil {
		return APIKey{}, sqlAuth(e)
	}
	if k.UserID != owner {
		return APIKey{}, ErrNotFound
	}
	return k, nil
}

func (s *SQLStore) CountTemporaryAPIKeys(ctx context.Context, owner string, now time.Time) (int, error) {
	keys, e := s.keysWhere(ctx, func(k APIKey) bool {
		return k.UserID == owner && k.Temporary && k.Expires != nil && k.Expires.After(now)
	})
	return len(keys), e
}

// ExtendAPIKey moves a temporary key's expiry forward in both copies; it
// never shortens it. The row's expires_at follows, so pruning keeps it.
func (s *SQLStore) ExtendAPIKey(ctx context.Context, id string, expires time.Time) error {
	return s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var k APIKey
		if e := t.Get("keys", id, &k); e != nil {
			return sqlAuth(e)
		}
		if !k.Temporary || k.Expires == nil || !k.Expires.Before(expires) {
			return nil
		}
		k.Expires = &expires
		if e := t.Put("key_hashes", k.Hash, k); e != nil {
			return e
		}
		return t.Put("keys", k.ID, k)
	})
}

// CLI codes are rows of their own namespace; their expires_at lets the
// periodic prune remove unused ones.
func (s *SQLStore) PutCLICode(ctx context.Context, c CLICode) error {
	return s.put(ctx, "cli_codes", c.ID, c)
}

// TakeCLICode reads and deletes the code in one serializable transaction.
func (s *SQLStore) TakeCLICode(ctx context.Context, id string, now time.Time) (CLICode, error) {
	var c CLICode
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		if e := t.Get("cli_codes", id, &c); e != nil {
			return sqlAuth(e)
		}
		return t.Delete("cli_codes", id)
	})
	if e == nil && !c.Expires.After(now) {
		e = ErrNotFound // expired: deleted all the same
	}
	if e != nil {
		return CLICode{}, e
	}
	return c, nil
}

// The SQL store keeps personal and temporary API keys like the Mongo store.
var (
	_ APIKeyStore       = (*SQLStore)(nil)
	_ TemporaryKeyStore = (*SQLStore)(nil)
	_ TemporaryKeyStore = (*MongoStore)(nil)
)

func (s *SQLStore) ResetIdentity(ctx context.Context) error {
	return s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		for _, ns := range []string{"users", "sessions", "flows", "access", "keys", "key_hashes", "cli_codes"} {
			if e := t.Clear(ns); e != nil {
				return e
			}
		}
		return nil
	})
}

// AdmitUser commits the first administrator and profile together. No rejected
// identity creates a user record, session or permanent administrator claim.
func (s *SQLStore) AdmitUser(ctx context.Context, u User, allow bool) (User, bool, error) {
	first := false
	e := s.DB.Write(ctx, func(t *sqlstore.Tx) error {
		var a AccessControl
		if e := t.Get("access", accessID, &a); e != nil {
			return e
		}
		if !a.valid() {
			return errors.New("invalid access state")
		}
		var old User
		e := t.Get("users", u.ID, &old)
		if e == nil {
			u.Created = old.Created
			u.Enabled = old.Enabled
		} else if !errors.Is(e, sqlstore.Missing) {
			return e
		}
		if !u.Enabled {
			return ErrRegistrationClosed
		}
		if a.BootstrapPending {
			a.BootstrapPending = false
			a.AdminIDs = []string{u.ID}
			a.FounderID = u.ID
			a.Revision++
			a.Updated = time.Now().UTC()
			a.Events = []RoleEvent{{Actor: u.ID, Target: u.ID, Role: roleAdmin, At: a.Updated}}
			if e = t.Put("access", accessID, a); e != nil {
				return e
			}
			first = true
		} else if a.role(u.ID) != roleAdmin && !allow {
			return ErrRegistrationClosed
		}
		return t.Put("users", u.ID, u)
	})
	return u, first, e
}
