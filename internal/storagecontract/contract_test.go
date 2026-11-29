package storagecontract

import (
	"bytes"
	"context"
	"errors"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/secretstore"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/context4ai/sourcegraph/internal/sqlstore"
	"github.com/context4ai/sourcegraph/internal/sso"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type admission interface {
	AdmitUser(context.Context, sso.User, bool) (sso.User, bool, error)
}

func TestBackendContract(t *testing.T) {
	drivers := []string{"sqlite"}
	if os.Getenv("TEST_POSTGRES_URL") != "" {
		drivers = append(drivers, "postgres")
	}
	if os.Getenv("TEST_MONGODB_URL") != "" {
		drivers = append(drivers, "mongodb")
	}
	for _, driver := range drivers {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			var repos service.Store
			var auth sso.Store
			var settings sitesettings.Store
			var secrets func(...secretstore.KeySeed) (*secretstore.Store, error)
			if driver == "mongodb" {
				db, e := control.Connect(ctx, os.Getenv("TEST_MONGODB_URL"))
				if e != nil {
					t.Fatal(e)
				}
				defer db.Close(ctx)
				repos = db
				auth = &sso.MongoStore{DB: db.AuthDatabase()}
				settings = &sitesettings.MongoStore{DB: db.AuthDatabase()}
				secrets = func(seed ...secretstore.KeySeed) (*secretstore.Store, error) {
					return secretstore.New(ctx, db.AuthDatabase(), seed...)
				}
			} else {
				dsn := os.Getenv("TEST_POSTGRES_URL")
				if driver == "sqlite" {
					dsn = filepath.Join(t.TempDir(), "db")
				}
				db, e := sqlstore.Open(ctx, driver, dsn)
				if e != nil {
					t.Fatal(e)
				}
				defer db.Close()
				repos = &control.SQL{DB: db}
				auth = &sso.SQLStore{DB: db}
				settings = &sitesettings.SQLStore{DB: db}
				secrets = func(seed ...secretstore.KeySeed) (*secretstore.Store, error) {
					return secretstore.NewSQL(ctx, db, seed...)
				}
			}
			r := control.Repository{ID: control.ID("context4ai/context"), Name: "context4ai/context", Revision: 1, JobFailures: []control.JobFailure{{ID: "failed-task", Code: "INDEX_FAILED", Attempt: 2}}}
			if e := repos.Create(ctx, r); e != nil {
				t.Fatal(e)
			}
			lease := r
			lease.LeaseRevision = 1
			if e := repos.ReplaceLease(ctx, lease, 1); e != nil {
				t.Fatal(e)
			}
			r.Revision = 2
			if e := repos.Replace(ctx, r, 1); e == nil {
				t.Fatal("stale lease accepted")
			}
			got, e := repos.Get(ctx, r.Name)
			if e != nil || got.LeaseRevision != 1 || len(got.JobFailures) != 1 || got.JobFailures[0].Code != "INDEX_FAILED" {
				t.Fatal(got, e)
			}
			a, e := repos.NextGeneration(ctx)
			if e != nil {
				t.Fatal(e)
			}
			b, e := repos.NextGeneration(ctx)
			if e != nil || b <= a {
				t.Fatal(a, b, e)
			}
			config, e := sitesettings.New(ctx, settings, true)
			if e != nil {
				t.Fatal(e)
			}
			if config.Snapshot().Access.Values.AllowRegistration {
				t.Fatal("registration open by default")
			}
			if _, e = auth.CreateAccess(ctx, sso.AccessControl{ID: "website", Revision: 1, BootstrapPending: true}); e != nil {
				t.Fatal(e)
			}
			if indexed, ok := auth.(interface{ EnsureIndexes(context.Context) error }); ok {
				if e = indexed.EnsureIndexes(ctx); e != nil {
					t.Fatal(e)
				}
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			key := bytes.Repeat([]byte{42}, 32)
			vault, e := secrets(func() ([]byte, error) { return key, nil })
			if e != nil {
				t.Fatal(e)
			}
			if !bytes.Equal(vault.Key(), key) {
				t.Fatal("legacy key not imported")
			}
			token, e := vault.Ensure(ctx, "service-api-token", []byte("existing-service-token-long-enough-for-contract"))
			if e != nil {
				t.Fatal(e)
			}
			fresh, e := secrets(func() ([]byte, error) { t.Fatal("existing key must not read host seed"); return nil, nil })
			if e != nil {
				t.Fatal(e)
			}
			recovered, e := fresh.Ensure(ctx, "service-api-token", []byte("must-not-replace"))
			if e != nil || !bytes.Equal(token, recovered) {
				t.Fatal("secret changed across reopen", e)
			}

			winners := 0
			for _, id := range []string{"google-owner", "github-owner"} {
				wg.Add(1)
				go func(id string) {
					defer wg.Done()
					_, first, e := auth.(admission).AdmitUser(ctx, sso.User{ID: id, Issuer: id, Subject: id, Enabled: true, Created: time.Now()}, false)
					mu.Lock()
					defer mu.Unlock()
					if e == nil && first {
						winners++
					} else if !errors.Is(e, sso.ErrRegistrationClosed) {
						t.Errorf("admission error: %v", e)
					}
				}(id)
			}
			wg.Wait()
			if winners != 1 {
				t.Fatalf("administrators: %d", winners)
			}
			users, e := auth.ListUsers(ctx, sso.UserQuery{Limit: 10}, nil)
			if e != nil || len(users) != 1 {
				t.Fatalf("rejected identity persisted: %d %v", len(users), e)
			}
			if e = auth.PutFlow(ctx, sso.Flow{ID: "once", Binding: "browser", Expires: time.Now().Add(time.Minute)}); e != nil {
				t.Fatal(e)
			}
			if _, e = auth.ConsumeFlow(ctx, "once", "browser", time.Now()); e != nil {
				t.Fatal(e)
			}
			if _, e = auth.ConsumeFlow(ctx, "once", "browser", time.Now()); !errors.Is(e, sso.ErrNotFound) {
				t.Fatal("flow replay", e)
			}
			temporaryKeyContract(t, ctx, auth)
		})
	}
}

type temporaryKeys interface {
	sso.APIKeyStore
	sso.TemporaryKeyStore
	FindAPIKey(context.Context, string) (sso.APIKey, error)
}

// temporaryKeyContract: temporary keys follow their parent, keep their
// scope, extend monotonically, and CLI codes are taken once.
func temporaryKeyContract(t *testing.T, ctx context.Context, auth sso.Store) {
	store, ok := auth.(temporaryKeys)
	if !ok {
		t.Fatal("store does not keep temporary keys")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	key := func(id, parent string, tags []string, expires time.Duration) sso.APIKey {
		k := sso.APIKey{ID: id, UserID: "u1", Name: id, Hash: "hash-" + id, Created: now, Tags: tags}
		if parent != "" {
			k.Temporary, k.ReadOnly, k.ParentID, k.Expires, k.MaxExpires = true, true, parent, at(expires), at(24*time.Hour)
		}
		return k
	}
	create := func(keys ...sso.APIKey) {
		t.Helper()
		for _, k := range keys {
			if e := store.CreateAPIKey(ctx, k); e != nil {
				t.Fatal(e)
			}
		}
	}
	create(key("p", "", []string{"app"}, 0), key("q", "", []string{"other"}, 0),
		key("t1", "p", []string{"app"}, time.Hour), key("t2", "p", []string{"other"}, time.Hour),
		key("t3", "q", []string{"app"}, time.Hour), key("t4", "q", nil, -time.Minute))
	if _, e := store.GetAPIKey(ctx, "u2", "p"); !errors.Is(e, sso.ErrNotFound) {
		t.Fatal("foreign key returned", e)
	}
	if n, e := store.CountTemporaryAPIKeys(ctx, "u1", now); e != nil || n != 3 {
		t.Fatalf("live temporary keys: %d %v", n, e)
	}
	if e := store.ExtendAPIKey(ctx, "t1", now.Add(3*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if e := store.ExtendAPIKey(ctx, "t1", now.Add(2*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if k, e := store.FindAPIKey(ctx, "hash-t1"); e != nil || !k.Expires.Equal(now.Add(3*time.Hour)) {
		t.Fatalf("extension: %v %v", k.Expires, e)
	}
	if k, e := store.GetAPIKey(ctx, "u1", "t1"); e != nil || !k.Expires.Equal(now.Add(3*time.Hour)) || !k.Temporary || k.ParentID != "p" {
		t.Fatalf("extension by id: %+v %v", k, e)
	}
	if ok, e := store.UpdateAPIKeyScope(ctx, "u1", "t1", nil, false); ok || e != nil {
		t.Fatalf("temporary key rescoped: %v %v", ok, e)
	}
	if ok, e := store.UpdateAPIKeyScope(ctx, "u1", "p", []string{"app"}, true); !ok || e != nil {
		t.Fatalf("rescope parent: %v %v", ok, e)
	}
	for _, id := range []string{"t1", "t2"} {
		if _, e := store.GetAPIKey(ctx, "u1", id); !errors.Is(e, sso.ErrNotFound) {
			t.Fatalf("%s survived its parent's rescope: %v", id, e)
		}
		if _, e := store.FindAPIKey(ctx, "hash-"+id); !errors.Is(e, sso.ErrNotFound) {
			t.Fatalf("%s digest survived: %v", id, e)
		}
	}
	// Rename: p changes and loses t1/t2, t3 (of the unchanged q) holds the
	// tag and is deleted: four keys, each counted once.
	create(key("t1", "p", []string{"app"}, time.Hour), key("t2", "p", []string{"other"}, time.Hour))
	if n, e := store.RenameScopeTag(ctx, "app", "application", true); e != nil || n != 4 {
		t.Fatalf("rename: %d %v", n, e)
	}
	if k, e := store.GetAPIKey(ctx, "u1", "p"); e != nil || len(k.Tags) != 1 || k.Tags[0] != "application" {
		t.Fatalf("renamed parent: %+v %v", k, e)
	}
	if _, e := store.GetAPIKey(ctx, "u1", "q"); e != nil {
		t.Fatal("unchanged key deleted", e)
	}
	create(key("t5", "q", nil, time.Hour))
	if ok, e := store.DeleteAPIKey(ctx, "u1", "q"); !ok || e != nil {
		t.Fatalf("delete parent: %v %v", ok, e)
	}
	if _, e := store.GetAPIKey(ctx, "u1", "t5"); !errors.Is(e, sso.ErrNotFound) {
		t.Fatal("temporary key survived its parent", e)
	}

	// Codes are taken at most once, also concurrently; an expired one is not.
	if e := store.PutCLICode(ctx, sso.CLICode{ID: "cli-code:once", Kind: "cli-code", UserID: "u1", ParentID: "p", Client: "test", Created: now, Expires: now.Add(time.Minute)}); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, e := store.TakeCLICode(ctx, "cli-code:once", now)
			mu.Lock()
			defer mu.Unlock()
			if e == nil && c.ParentID == "p" {
				taken++
			} else if !errors.Is(e, sso.ErrNotFound) {
				t.Errorf("take: %v", e)
			}
		}()
	}
	wg.Wait()
	if taken != 1 {
		t.Fatalf("code taken %d times", taken)
	}
	if e := store.PutCLICode(ctx, sso.CLICode{ID: "cli-code:old", Kind: "cli-code", UserID: "u1", ParentID: "p", Created: now, Expires: now.Add(time.Minute)}); e != nil {
		t.Fatal(e)
	}
	if _, e := store.TakeCLICode(ctx, "cli-code:old", now.Add(2*time.Minute)); !errors.Is(e, sso.ErrNotFound) {
		t.Fatal("expired code taken", e)
	}
}
