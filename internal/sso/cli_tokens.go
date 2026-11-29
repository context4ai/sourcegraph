package sso

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
)

// Temporary command-line tokens: a caller authenticated with a personal token
// (on MCP, authorize_cli) gets a one-time code; a command line exchanges it,
// without signing in, for a temporary read-only key of the same owner with
// the caller key's scope. The plaintext token therefore travels only between
// the command line and the site.
const (
	// CLICodeLifetime is how long an authorization code may be exchanged.
	CLICodeLifetime = 10 * time.Minute
	// TemporaryKeyIdle: a temporary key expires this long after its last use.
	TemporaryKeyIdle = 3 * time.Hour
	// TemporaryKeyLifetime caps a temporary key, however often it is used.
	TemporaryKeyLifetime = 24 * time.Hour
	// MaxTemporaryKeys is how many unexpired temporary keys one user may hold.
	MaxTemporaryKeys = 20
	// temporaryKeyExtendEvery: a use extends the expiry only when the last
	// extension is older than this, which bounds the writes per key.
	temporaryKeyExtendEvery = 5 * time.Minute
	cliCodePrefix           = "sgc_"
)

var (
	// ErrTokenReadOnly: a read-only token asked for something other than
	// retrieval or content preparation.
	ErrTokenReadOnly = errors.New("token is read-only")
	// ErrInvalidCLICode: the code is unknown, used, expired, or its key or
	// owner is no longer valid.
	ErrInvalidCLICode = errors.New("invalid authorization code")
	// ErrTemporaryKeyLimit: the owner already holds MaxTemporaryKeys.
	ErrTemporaryKeyLimit = errors.New("temporary token limit reached")
)

// CLICode is a stored authorization code; only its digest is kept.
type CLICode struct {
	ID       string    `bson:"_id"` // "cli-code:" + digest(code)
	Kind     string    `bson:"kind"`
	UserID   string    `bson:"user_id"`
	ParentID string    `bson:"parent_id"`
	Client   string    `bson:"client"`
	Created  time.Time `bson:"created_at"`
	Expires  time.Time `bson:"expires_at"`
}

// TemporaryKeyStore is the storage temporary keys need besides APIKeyStore.
type TemporaryKeyStore interface {
	// GetAPIKey returns the owner's key by id.
	GetAPIKey(ctx context.Context, owner, id string) (APIKey, error)
	// CountTemporaryAPIKeys counts the owner's temporary keys valid at now.
	CountTemporaryAPIKeys(ctx context.Context, owner string, now time.Time) (int, error)
	// ExtendAPIKey moves a temporary key's expiry forward to expires.
	ExtendAPIKey(ctx context.Context, id string, expires time.Time) error
	PutCLICode(context.Context, CLICode) error
	// TakeCLICode removes and returns an unexpired code in one step, so a
	// code is exchanged at most once; ErrNotFound otherwise.
	TakeCLICode(ctx context.Context, id string, now time.Time) (CLICode, error)
}

func cliCodeID(code string) string { return "cli-code:" + digest(code) }

// CLIAuthorization is an issued code. Digest identifies it in logs.
type CLIAuthorization struct {
	Code     string
	Expires  time.Time
	UserID   string
	ParentID string
	Client   string
	Digest   string
}

// cliClient is the display name a command line gave, or "command line".
func cliClient(client string) string {
	client = strings.TrimSpace(client)
	if client == "" || len(client) > 64 || strings.ContainsAny(client, "\r\n\x00") {
		return "command line"
	}
	return client
}

// AuthorizeCLI stores a one-time code for the personal key that
// authenticated ctx; ctx must come from a live lookup (RecheckAPIKey). A
// read-only key cannot authorize (ErrTokenReadOnly); without a personal key
// it answers ErrNotFound.
func (h *Handler) AuthorizeCLI(ctx context.Context, client string) (CLIAuthorization, error) {
	parts := strings.Split(identity.Actor(ctx), ":")
	if len(parts) != 3 || parts[0] != "api-key" || parts[1] == "" || parts[2] == "" {
		return CLIAuthorization{}, ErrNotFound
	}
	if identity.ReadOnlyToken(ctx) {
		return CLIAuthorization{}, ErrTokenReadOnly
	}
	store, ok := h.store.(TemporaryKeyStore)
	if !ok {
		return CLIAuthorization{}, errAuthStorageUnavailable
	}
	now := h.clock().UTC()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Refuse early so a code is not spent on an exchange that must fail; the
	// exchange checks again.
	live, err := store.CountTemporaryAPIKeys(ctx, parts[1], now)
	if err != nil {
		return CLIAuthorization{}, errAuthStorageUnavailable
	}
	if live >= MaxTemporaryKeys {
		return CLIAuthorization{}, ErrTemporaryKeyLimit
	}
	code := cliCodePrefix + random()
	record := CLICode{ID: cliCodeID(code), Kind: "cli-code", UserID: parts[1], ParentID: parts[2], Client: cliClient(client), Created: now, Expires: now.Add(CLICodeLifetime)}
	if err := store.PutCLICode(ctx, record); err != nil {
		return CLIAuthorization{}, errAuthStorageUnavailable
	}
	return CLIAuthorization{Code: code, Expires: record.Expires, UserID: record.UserID, ParentID: record.ParentID, Client: record.Client, Digest: digest(code)[:12]}, nil
}

// ExchangeCLICode consumes a code and creates the temporary read-only key:
// the caller key's current scope, expiry TemporaryKeyIdle from now, at most
// TemporaryKeyLifetime. The returned key holds the plaintext.
func (h *Handler) ExchangeCLICode(ctx context.Context, code string) (APIKey, error) {
	if !strings.HasPrefix(code, cliCodePrefix) || len(code) > 128 {
		return APIKey{}, ErrInvalidCLICode
	}
	store, ok := h.store.(TemporaryKeyStore)
	keys, ok2 := h.store.(APIKeyStore)
	if !ok || !ok2 {
		return APIKey{}, errAuthStorageUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	now := h.clock().UTC()
	grant, err := store.TakeCLICode(ctx, cliCodeID(code), now)
	if errors.Is(err, ErrNotFound) {
		return APIKey{}, ErrInvalidCLICode
	}
	if err != nil {
		return APIKey{}, errAuthStorageUnavailable
	}
	// The caller key may have been deleted, rescoped or expired meanwhile:
	// the new key follows its current state.
	parent, err := store.GetAPIKey(ctx, grant.UserID, grant.ParentID)
	if errors.Is(err, ErrNotFound) || (err == nil && (parent.Temporary || parent.ReadOnly || (parent.Expires != nil && !parent.Expires.After(now)))) {
		return APIKey{}, ErrInvalidCLICode
	}
	if err != nil {
		return APIKey{}, errAuthStorageUnavailable
	}
	user, err := h.store.GetUser(ctx, grant.UserID)
	if errors.Is(err, ErrNotFound) || (err == nil && !user.Enabled) {
		return APIKey{}, ErrInvalidCLICode
	}
	if err != nil {
		return APIKey{}, errAuthStorageUnavailable
	}
	live, err := store.CountTemporaryAPIKeys(ctx, grant.UserID, now)
	if err != nil {
		return APIKey{}, errAuthStorageUnavailable
	}
	if live >= MaxTemporaryKeys {
		return APIKey{}, ErrTemporaryKeyLimit
	}
	raw := "sgk_" + random()
	expires, limit := now.Add(TemporaryKeyIdle), now.Add(TemporaryKeyLifetime)
	name := "CLI · " + grant.Client + " · temporary · " + now.Local().Format("01-02 15:04")
	record := APIKey{ID: random(), UserID: grant.UserID, Name: name, Hash: digest(raw), Key: raw, Prefix: raw[:12], Created: now, Expires: &expires, Tags: parent.Tags, ExcludePublic: parent.ExcludePublic, Temporary: true, ReadOnly: true, ParentID: parent.ID, MaxExpires: &limit}
	// Only the digest is kept: a temporary key is shown once, to the CLI.
	stored := record
	stored.Key = ""
	if err = keys.CreateAPIKey(ctx, stored); err != nil {
		return APIKey{}, errAuthStorageUnavailable
	}
	return record, nil
}

// TouchAPIKey records a use of the personal token in authorization: a
// temporary key is extended (extendTemporary). Call it only once the request
// has passed every check, so refused requests do not write; it reads the
// authentication the request just made and does nothing without one.
func (h *Handler) TouchAPIKey(ctx context.Context, authorization string) {
	raw, ok := apiKeyFromHeader(authorization)
	if !ok {
		return
	}
	hash := digest(raw)
	key, ok := h.queryCache().key("k:" + hash)
	if ok && validKey(key, hash, h.clock()) {
		h.extendTemporary(ctx, hash, key)
	}
}

// extendTemporary moves a used temporary key's expiry to TemporaryKeyIdle
// from now, capped at its MaxExpires, when the last extension is more than
// temporaryKeyExtendEvery old. A failed write is retried on a later use.
func (h *Handler) extendTemporary(ctx context.Context, hash string, key APIKey) {
	if !key.Temporary || key.Expires == nil || key.MaxExpires == nil {
		return
	}
	now := h.clock()
	next := now.Add(TemporaryKeyIdle)
	if next.After(*key.MaxExpires) {
		next = *key.MaxExpires
	}
	// The expiry was last set TemporaryKeyIdle before it falls.
	if now.Add(TemporaryKeyIdle).Sub(*key.Expires) <= temporaryKeyExtendEvery || !next.After(*key.Expires) {
		return
	}
	store, ok := h.store.(TemporaryKeyStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	next = next.UTC()
	if store.ExtendAPIKey(ctx, key.ID, next) == nil {
		h.queryCache().extend("k:"+hash, next)
	}
}
