package codecredentials

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// Saving a GitHub token records GitHub's expiry for it in the background.
func TestGitHubTokenExpiryReadAfterSave(t *testing.T) {
	expiry := "2027-01-05 08:00:00 UTC"
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token ghp_expiring_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if expiry != "" {
			w.Header().Set("GitHub-Authentication-Token-Expiration", expiry)
		}
		w.Write([]byte(`{}`))
	}))
	defer gh.Close()
	previous := GitHubUserAPI
	GitHubUserAPI = gh.URL
	t.Cleanup(func() { GitHubUserAPI = previous })

	ctx := context.Background()
	m, err := New(t.TempDir(), &FileStore{Path: filepath.Join(t.TempDir(), "c.json")})
	if err != nil {
		t.Fatal(err)
	}
	token := "ghp_expiring_token"
	typed := time.Date(2030, 12, 18, 0, 0, 0, 0, time.UTC)
	saved, err := m.Save(ctx, Global, "github", Input{Token: &token, Expires: &typed})
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC)
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, _, _ := m.load(ctx, Global, "github")
		if r.Expires != nil && r.Expires.Equal(want) {
			if r.Revision != saved.Revision {
				t.Fatalf("revision changed: %d -> %d", saved.Revision, r.Revision)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expiry not learned: %v", r.Expires)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A token without an expiry keeps what was saved.
	expiry = ""
	m2, _ := New(t.TempDir(), &FileStore{Path: filepath.Join(t.TempDir(), "d.json")})
	if _, err := m2.Save(ctx, Global, "github", Input{Token: &token, Expires: &typed}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if r, _, _ := m2.load(ctx, Global, "github"); r.Expires == nil || !r.Expires.Equal(typed) {
		t.Fatalf("no-expiry token changed the date: %v", r.Expires)
	}
}

func TestProxyURL(t *testing.T) {
	if u := proxyURL([]string{"no_proxy=x", "http_proxy=http://h:1", "https_proxy=http://s:2"}); u == nil || u.Host != "s:2" {
		t.Fatalf("%v", u)
	}
	if u := proxyURL(nil); u != nil {
		t.Fatalf("%v", u)
	}
}
