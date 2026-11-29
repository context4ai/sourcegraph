package sso

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/sqlstore"
)

// The SQL store keeps personal API keys with scopes: the token pages and
// the MCP visibility view need every APIKeyStore method.
func TestSQLStoreAPIKeyScopes(t *testing.T) {
	ctx := context.Background()
	db, err := sqlstore.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var store Store = &SQLStore{DB: db}
	keys, ok := store.(APIKeyStore)
	if !ok {
		t.Fatal("SQLStore is not an APIKeyStore")
	}
	s := store.(*SQLStore)
	for _, k := range []APIKey{{ID: "k1", UserID: "alice", Hash: "h1", Created: time.Now()}, {ID: "k2", UserID: "bob", Hash: "h2", Created: time.Now(), Tags: []string{"Live"}}} {
		if err := keys.CreateAPIKey(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := keys.UpdateAPIKeyScope(ctx, "bob", "k1", []string{"x"}, true); err != nil || changed {
		t.Fatalf("someone else's key: %v %v", changed, err)
	}
	if changed, err := keys.UpdateAPIKeyScope(ctx, "alice", "k1", []string{"live"}, true); err != nil || !changed {
		t.Fatalf("own key: %v %v", changed, err)
	}
	found, err := s.FindAPIKey(ctx, "h1")
	if err != nil || len(found.Tags) != 1 || !found.ExcludePublic {
		t.Fatalf("hash copy not updated: %+v %v", found, err)
	}
	if n, err := keys.RenameScopeTag(ctx, "LIVE", "prod", true); err != nil || n != 2 {
		t.Fatalf("rename: %d %v", n, err)
	}
	list, err := keys.ListAPIKeys(ctx, "bob", "", 10)
	if err != nil || len(list) != 1 || len(list[0].Tags) != 1 || list[0].Tags[0] != "prod" {
		t.Fatalf("renamed: %+v %v", list, err)
	}
	if found, _ = s.FindAPIKey(ctx, "h2"); len(found.Tags) != 1 || found.Tags[0] != "prod" {
		t.Fatalf("hash copy not renamed: %+v", found)
	}
}

// SQL has no TTL index: the periodic prune removes temporary keys past their
// expiry and unused CLI codes; keys without an expiry stay.
func TestSQLPruneRemovesExpiredTemporaryKeysAndCodes(t *testing.T) {
	ctx := context.Background()
	db, err := sqlstore.Open(ctx, "sqlite", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &SQLStore{DB: db}
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	for _, k := range []APIKey{
		{ID: "p", UserID: "u", Hash: "hp", Created: time.Now()},
		{ID: "old", UserID: "u", Hash: "ho", Created: time.Now(), Temporary: true, ReadOnly: true, ParentID: "p", Expires: &past, MaxExpires: &future},
		{ID: "live", UserID: "u", Hash: "hl", Created: time.Now(), Temporary: true, ReadOnly: true, ParentID: "p", Expires: &future, MaxExpires: &future},
	} {
		if err := s.CreateAPIKey(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutCLICode(ctx, CLICode{ID: "cli-code:x", Kind: "cli-code", Expires: past}); err != nil {
		t.Fatal(err)
	}
	if err := db.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"p": true, "old": false, "live": true} {
		if _, err := s.GetAPIKey(ctx, "u", id); (err == nil) != want {
			t.Errorf("%s kept=%v", id, err == nil)
		}
	}
	if _, err := s.FindAPIKey(ctx, "ho"); err == nil {
		t.Error("expired digest kept")
	}
	var c CLICode
	if err := db.Get(ctx, "cli_codes", "cli-code:x", &c); err == nil {
		t.Error("expired code kept")
	}
}
