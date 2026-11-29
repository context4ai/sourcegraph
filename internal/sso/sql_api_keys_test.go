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
