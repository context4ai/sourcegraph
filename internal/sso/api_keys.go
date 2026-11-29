package sso

import (
	"context"

	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// APIKey keeps the digest for authentication and the plaintext so its owner can list and copy it.
// Keys created before plaintext was stored have an empty Key and show only the prefix.
type APIKey struct {
	ID      string     `bson:"_id" json:"id"`
	UserID  string     `bson:"user_id" json:"-"`
	Name    string     `bson:"name" json:"name"`
	Hash    string     `bson:"key_hash" json:"-"`
	Key     string     `bson:"key,omitempty" json:"key,omitempty"`
	Prefix  string     `bson:"key_prefix" json:"key_prefix"`
	Created time.Time  `bson:"created_at" json:"created_at"`
	Expires *time.Time `bson:"expires_at,omitempty" json:"expires_at"`
	// Tags narrows the key to repositories with any of these tags; empty
	// means all tags. ExcludePublic also drops public repositories. Keys
	// without either behave as before scopes existed.
	Tags          []string `bson:"scope_tags,omitempty" json:"tags"`
	ExcludePublic bool     `bson:"exclude_public,omitempty" json:"exclude_public"`
	// Temporary keys are issued to a command line through authorize_cli
	// (cli_tokens.go): read-only, created from the caller's key (ParentID)
	// with its scope, valid TemporaryKeyIdle after their last use and never
	// after MaxExpires. Keys without these fields behave as before.
	Temporary  bool       `bson:"temporary,omitempty" json:"temporary"`
	ReadOnly   bool       `bson:"read_only,omitempty" json:"read_only"`
	ParentID   string     `bson:"parent_id,omitempty" json:"parent_id"`
	MaxExpires *time.Time `bson:"max_expires_at,omitempty" json:"max_expires_at"`
}

// Scope is the identity scope this key grants.
func (k APIKey) Scope() identity.Scope {
	return identity.Scope{Tags: k.Tags, ExcludePublic: k.ExcludePublic}
}

type APIKeyStore interface {
	CreateAPIKey(context.Context, APIKey) error
	ListAPIKeys(context.Context, string, string, int) ([]APIKey, error)
	// DeleteAPIKey deletes the owner's key and the temporary keys created from
	// it; true with an error when only deleting the temporary keys failed.
	DeleteAPIKey(context.Context, string, string) (bool, error)
	// UpdateAPIKeyScope changes the scope of the owner's key and deletes the
	// temporary keys created from it; false when missing or temporary (a
	// temporary key keeps its parent's scope). True with an error: the scope
	// changed but deleting the temporary keys failed.
	UpdateAPIKeyScope(ctx context.Context, owner, id string, tags []string, excludePublic bool) (bool, error)
	// RenameScopeTag adds `to` to every key scope holding `from` (without case)
	// and, when dropFrom, removes `from`; temporary keys holding `from` and
	// those created from a changed key are deleted instead. It returns the
	// number of keys actually changed or deleted, each counted once.
	RenameScopeTag(ctx context.Context, from, to string, dropFrom bool) (int, error)
}

// normalizeScope validates scope input like repository tags.
func normalizeScope(tags []string) ([]string, bool) {
	out, err := control.NormalizeTags(tags)
	return out, err == nil
}

func (h *Handler) apiKeys(w http.ResponseWriter, r *http.Request) {
	collection := r.URL.Path == Prefix+"api-keys"
	id := strings.TrimPrefix(r.URL.Path, Prefix+"api-keys/")
	if !collection && (id == "" || len(id) > 128 || strings.Contains(id, "/")) {
		fail(w, 404, "NOT_FOUND")
		return
	}
	allow := "PATCH, DELETE"
	if collection {
		allow = "GET, POST"
	}
	if (collection && r.Method != "GET" && r.Method != "POST") || (!collection && r.Method != "DELETE" && r.Method != "PATCH") {
		w.Header().Set("Allow", allow)
		fail(w, 405, "METHOD_NOT_ALLOWED")
		return
	}
	session, user, err := h.session(r)
	if err != nil {
		h.authError(w, err)
		return
	}
	if r.Method != "GET" && !h.csrf(r, session) {
		fail(w, 403, "CSRF_REQUIRED")
		return
	}
	if r.Method != "GET" && session.Scoped {
		// A token limited to some repositories cannot create, rescope or
		// delete tokens; otherwise its scope would not limit anything.
		fail(w, 403, "TOKEN_SCOPE_LOCKED")
		return
	}
	store, ok := h.store.(APIKeyStore)
	if !ok {
		fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	switch r.Method {
	case "POST":
		// allow_prepare is still accepted from older pages and ignored: every key
		// may prepare repositories its owner can read.
		var input struct {
			AllowPrepare  bool       `json:"allow_prepare"`
			Name          string     `json:"name"`
			Expires       *time.Time `json:"expires_at"`
			Tags          []string   `json:"tags"`
			ExcludePublic bool       `json:"exclude_public"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		var trailing any
		if decoder.Decode(&trailing) != io.EOF {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		input.Name = strings.TrimSpace(input.Name)
		now := time.Now().UTC()
		if input.Name == "" || len(input.Name) > 128 || strings.ContainsAny(input.Name, "\r\n\x00") || (input.Expires != nil && !input.Expires.After(now)) {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		tags, valid := normalizeScope(input.Tags)
		if !valid {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		raw := "sgk_" + random()
		record := APIKey{ID: random(), UserID: user.ID, Name: input.Name, Hash: digest(raw), Key: raw, Prefix: raw[:12], Created: now, Expires: input.Expires, Tags: tags, ExcludePublic: input.ExcludePublic}
		if err = store.CreateAPIKey(ctx, record); err != nil {
			fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
			return
		}
		respond(w, 201, record)
	case "GET":
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > 100 {
				fail(w, 400, "INVALID_PAGINATION")
				return
			}
		}
		after := r.URL.Query().Get("after")
		if len(after) > 128 {
			fail(w, 400, "INVALID_PAGINATION")
			return
		}
		items, err := store.ListAPIKeys(ctx, user.ID, after, limit+1)
		if err != nil {
			fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
			return
		}
		next := ""
		if len(items) > limit {
			items = items[:limit]
			next = items[len(items)-1].ID
		}
		if items == nil {
			items = []APIKey{}
		}
		if session.Token {
			// A token never reveals the owner's other tokens.
			for i := range items {
				items[i].Key = ""
			}
		}
		respond(w, 200, map[string]any{"items": items, "next_cursor": next})
	case "PATCH":
		// Changes only the key's scope: tags ([] = all tags) and exclude_public.
		var input struct {
			Tags          *[]string `json:"tags"`
			ExcludePublic *bool     `json:"exclude_public"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || input.Tags == nil || input.ExcludePublic == nil {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		tags, valid := normalizeScope(*input.Tags)
		if !valid {
			fail(w, 400, "INVALID_API_KEY_INPUT")
			return
		}
		if temporary, ok := h.store.(TemporaryKeyStore); ok {
			// A temporary key keeps the scope copied from its parent; the
			// store refuses it too, this names the reason.
			key, err := temporary.GetAPIKey(ctx, user.ID, id)
			if err == nil && key.Temporary {
				fail(w, 400, "TEMPORARY_TOKEN_SCOPE_FIXED")
				return
			}
			if err != nil && !errors.Is(err, ErrNotFound) {
				fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
				return
			}
		}
		updated, err := store.UpdateAPIKeyScope(ctx, user.ID, id, tags, *input.ExcludePublic)
		if updated {
			// Also after a partial failure: the scope may have changed.
			h.clearQueryAuth()
		}
		if err != nil {
			fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
			return
		}
		if !updated {
			fail(w, 404, "NOT_FOUND")
			return
		}
		if tags == nil {
			tags = []string{}
		}
		respond(w, 200, map[string]any{"id": id, "tags": tags, "exclude_public": *input.ExcludePublic})
	case "DELETE":
		deleted, err := store.DeleteAPIKey(ctx, user.ID, id)
		if deleted {
			// Also when deleting its temporary keys failed afterwards.
			h.clearQueryAuth()
		}
		if err != nil {
			fail(w, 503, "API_KEY_STORAGE_UNAVAILABLE")
			return
		}
		// Missing and foreign-owned IDs deliberately have the same result.
		respond(w, 200, map[string]bool{"deleted": deleted})
	}
}

// RenameScopeTag updates token scopes after a tag rename (see APIKeyStore).
func (h *Handler) RenameScopeTag(ctx context.Context, from, to string, dropFrom bool) (int, error) {
	store, ok := h.store.(APIKeyStore)
	if !ok {
		return 0, nil // No stored keys, nothing to follow the rename.
	}
	n, err := store.RenameScopeTag(ctx, from, to, dropFrom)
	// A failure may follow a partial update: drop cached scopes either way.
	if n > 0 || err != nil {
		h.clearQueryAuth()
	}
	return n, err
}

// IssueAPIKey creates a personal API token for userID, e.g. after the user
// approved a command-line sign-in in the browser.
func (h *Handler) IssueAPIKey(ctx context.Context, userID, name string, expires time.Time) (APIKey, error) {
	store, ok := h.store.(APIKeyStore)
	if !ok {
		return APIKey{}, errors.New("api key storage unavailable")
	}
	raw := "sgk_" + random()
	now := time.Now().UTC()
	record := APIKey{ID: random(), UserID: userID, Name: name, Hash: digest(raw), Key: raw, Prefix: raw[:12], Created: now, Expires: &expires}
	return record, store.CreateAPIKey(ctx, record)
}

// RenameScope adds `to` to a scope holding `from` and drops `from` when asked;
// a scope without `from` is returned unchanged.
func RenameScope(tags []string, from, to string, dropFrom bool) []string {
	holds, hasTo := false, false
	for _, t := range tags {
		holds = holds || strings.EqualFold(t, from)
		hasTo = hasTo || strings.EqualFold(t, to)
	}
	if !holds {
		return tags
	}
	if strings.EqualFold(from, to) {
		// A change of case only: respell in place.
		out := make([]string, len(tags))
		for i, t := range tags {
			if strings.EqualFold(t, from) {
				t = to
			}
			out[i] = t
		}
		return out
	}
	out := []string{}
	for _, t := range tags {
		if dropFrom && strings.EqualFold(t, from) {
			continue
		}
		out = append(out, t)
	}
	if !hasTo {
		out = append(out, to)
	}
	return out
}
