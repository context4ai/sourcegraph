package sitesettings

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestParseProxyEnv(t *testing.T) {
	env, err := ParseProxyEnv(exampleProxyEnv)
	if err != nil || len(env) != 6 || !slices.Contains(env, "HTTPS_PROXY=http://proxy.example:3128") || !strings.HasPrefix(env[4], "no_proxy=localhost,.example.internal") {
		t.Fatalf("example: %v %v", env, err)
	}
	if env, err := ParseProxyEnv("# comment\n\nexport https_proxy=\"http://p:1\"\n"); err != nil || len(env) != 2 {
		t.Fatalf("export/comment/quotes: %v %v", env, err)
	}
	for _, bad := range []string{"PATH=/bin", "https_proxy=ftp://x:1", "https_proxy=not a url", "https_proxy", "LD_PRELOAD=/x.so"} {
		if _, err := ParseProxyEnv(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestGitHubProxySetting(t *testing.T) {
	ctx := context.Background()
	s, err := New(ctx, NewMemoryStore(), false)
	if err != nil {
		t.Fatal(err)
	}
	if v := s.Snapshot().GitHubProxy.Values; v.Enabled || v.Env != DefaultGitHubProxyEnv || s.GitHubProxyEnv() != nil {
		t.Fatalf("default should be off and empty: %+v", v)
	}
	update := func(enabled bool, env string) error {
		raw, _ := json.Marshal(map[string]any{"enabled": enabled, "env": env})
		_, err := s.Update(ctx, GitHubProxyName, s.Snapshot().GitHubProxy.Revision, raw, "admin")
		return err
	}
	if err := update(true, ""); err == nil {
		t.Fatal("enabled without proxy lines")
	}
	if err := update(true, "PATH=/tmp"); err == nil {
		t.Fatal("accepted a non-proxy variable")
	}
	if err := update(true, "https_proxy=http://proxy.example:3128"); err != nil {
		t.Fatal(err)
	}
	if env := s.GitHubProxyEnv(); !slices.Equal(env, []string{"https_proxy=http://proxy.example:3128", "HTTPS_PROXY=http://proxy.example:3128"}) {
		t.Fatalf("enabled env: %v", env)
	}
}

// The MongoDB store must read every section back.
func TestMongoStoreLoadsAllSections(t *testing.T) {
	uri := os.Getenv("SOURCEGRAPH_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SOURCEGRAPH_TEST_MONGO_URI not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(ctx)
	db := client.Database("sitesettings_test_" + time.Now().Format("150405"))
	defer db.Drop(ctx)
	store := &MongoStore{DB: db}
	s, err := New(ctx, store, false)
	if err != nil {
		t.Fatal(err)
	}
	records, err := store.Load(ctx)
	sections := []string{RepositoryDefaultsName, AccessName, CodeSourceName, AppearanceName, GitHubProxyName, StorageName, ReaderPrepareName}
	if err != nil || len(records) != len(sections) {
		t.Fatalf("loaded %d sections, want %d: %v", len(records), len(sections), err)
	}
	loaded := map[string]bool{}
	for _, r := range records {
		loaded[r.Name] = true
	}
	for _, name := range sections {
		if !loaded[name] {
			t.Fatalf("section %s not loaded: %v", name, loaded)
		}
	}
	raw, _ := json.Marshal(map[string]any{"enabled": true, "env": exampleProxyEnv})
	if _, err := s.Update(ctx, GitHubProxyName, s.Snapshot().GitHubProxy.Revision, raw, "admin"); err != nil {
		t.Fatal(err)
	}
	fresh, err := New(ctx, store, false)
	if err != nil || len(fresh.GitHubProxyEnv()) != 6 {
		t.Fatalf("reloaded: %v %v", fresh.GitHubProxyEnv(), err)
	}
}

const exampleProxyEnv = "http_proxy=http://proxy.example:3128\nhttps_proxy=http://proxy.example:3128\nno_proxy=localhost,.example.internal"
