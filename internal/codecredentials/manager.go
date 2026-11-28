package codecredentials

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
)

const Global = "global"

var unreadable = contract.Fail("CREDENTIAL_RECONFIGURATION_REQUIRED", "Credential cannot be decrypted; enter a new token.", 409)

type Record struct {
	ID         string     `bson:"_id"`
	Revision   int64      `bson:"revision"`
	Ciphertext []byte     `bson:"ciphertext"`
	Expires    *time.Time `bson:"expires_at,omitempty"`
	Invalid    bool       `bson:"invalid"`
	Updated    time.Time  `bson:"updated_at"`
	// EnvHash marks a status record for a deployment-environment token: it
	// applies only while the environment still supplies that token.
	EnvHash string `bson:"env_hash,omitempty"`
}
type Status struct {
	Revision   int64      `json:"revision"`
	Configured bool       `json:"configured"`
	Expires    *time.Time `json:"expires_at"`
	State      string     `json:"state"`
	Source     string     `json:"source"`
	// Retired marks an alias kept only for already registered repositories.
	Retired bool `json:"retired,omitempty"`
}
type Input struct {
	Revision int64      `json:"revision"`
	Token    *string    `json:"token,omitempty"`
	Expires  *time.Time `json:"expires_at"`
	Clear    bool       `json:"clear"`
}
type Candidate struct {
	Token       string
	owner, kind string
	revision    int64
}
type Manager struct {
	store Store
	aead  cipher.AEAD
	mu    sync.Mutex
	// GitHubProxy supplies the proxy lines (https_proxy=…) used to reach GitHub,
	// nil when off; it is used to read a saved token's expiry.
	GitHubProxy func() []string
}

// New reads deployment environment tokens through each code source's token_env.
func New(root string, store Store) (*Manager, error) {
	var key []byte
	var err error
	if persistent, ok := store.(interface {
		EncryptionKey(context.Context, func() ([]byte, error)) ([]byte, error)
	}); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		key, err = persistent.EncryptionKey(ctx, func() ([]byte, error) { return legacyKey(root) })
	} else if raw := os.Getenv("SOURCEGRAPH_CREDENTIAL_KEY"); raw != "" {
		key, err = base64.StdEncoding.DecodeString(raw)
	} else {
		path := filepath.Join(root, "code-credentials.key")
		info, e := os.Lstat(path)
		if e == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
			return nil, errors.New("unsafe code credential key permissions")
		}
		key, err = os.ReadFile(path)
		if os.IsNotExist(err) {
			key = make([]byte, 32)
			if _, err = rand.Read(key); err != nil {
				return nil, errors.New("cannot generate code credential key")
			}
			var f *os.File
			f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				_, err = f.Write(key)
				if err == nil {
					err = f.Sync()
				}
				f.Close()
			}
		}
	}
	if err != nil || len(key) != 32 {
		return nil, errors.New("code credential key unavailable; expected 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Manager{store: store, aead: aead}, nil
}
func recordID(owner, kind string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + kind))
	return hex.EncodeToString(sum[:])
}

// defaultProvider is the provider of repositories registered before providers were recorded.
const defaultProvider = "github"

func validKind(kind string) bool {
	for _, k := range codesources.Kinds() {
		if k == kind {
			return true
		}
	}
	return false
}
func (m *Manager) load(ctx context.Context, owner, kind string) (Record, string, error) {
	if !validKind(kind) {
		return Record{}, "", contract.Fail("INVALID_CREDENTIAL_KIND", "Unknown code source.", 400)
	}
	id := recordID(owner, kind)
	r, err := m.store.Get(ctx, id)
	if errors.Is(err, missing) {
		r = Record{ID: id}
		if owner == Global {
			env := codesources.EnvToken(kind)
			// Shared status of the environment token (every instance sees the
			// same "invalid" state); a changed token starts valid again.
			if status, err := m.store.Get(ctx, envStatusID(kind)); err == nil && env != "" && status.EnvHash == envHash(env) {
				r.Invalid = status.Invalid
			}
			return r, env, nil
		}
		return r, "", nil
	}
	if err != nil {
		return r, "", err
	}
	if len(r.Ciphertext) == 0 {
		return r, "", nil
	}
	n := m.aead.NonceSize()
	if len(r.Ciphertext) < n {
		return r, "", unreadable
	}
	plain, err := m.aead.Open(nil, r.Ciphertext[:n], r.Ciphertext[n:], []byte(id))
	if err != nil {
		return r, "", unreadable
	}
	return r, string(plain), nil
}
func status(r Record, token string, now time.Time) Status {
	st := Status{Revision: r.Revision, Configured: token != "", Expires: r.Expires, State: "empty", Source: "saved"}
	if r.Revision == 0 && token != "" {
		st.Source = "environment"
	}
	if token != "" {
		st.State = "ready"
		if r.Invalid {
			st.State = "invalid"
		} else if r.Expires != nil {
			if !now.Before(*r.Expires) {
				st.State = "expired"
			} else if r.Expires.Sub(now) <= 7*24*time.Hour {
				st.State = "expiring"
			}
		}
	}
	return st
}

// Status covers every visible source; a retired alias appears only while it still holds a token.
func (m *Manager) Status(ctx context.Context, owner string) (map[string]Status, error) {
	out := map[string]Status{}
	for _, kind := range codesources.Kinds() {
		r, t, err := m.load(ctx, owner, kind)
		if errors.Is(err, unreadable) {
			out[kind] = Status{Revision: r.Revision, Configured: true, Expires: r.Expires, State: "unreadable", Source: "saved", Retired: codesources.IsAlias(kind)}
			continue
		}
		if err != nil {
			return nil, err
		}
		st := status(r, t, time.Now())
		if codesources.IsAlias(kind) {
			if !st.Configured {
				continue
			}
			st.Retired = true
		}
		out[kind] = st
	}
	return out, nil
}
func (m *Manager) Save(ctx context.Context, owner, kind string, in Input) (Status, error) {
	r, token, err := m.load(ctx, owner, kind)
	if err != nil && !(errors.Is(err, unreadable) && (in.Token != nil || in.Clear)) {
		return Status{}, err
	}
	if r.Revision != in.Revision {
		return Status{}, conflict
	}
	if in.Clear {
		token = ""
		in.Expires = nil
	} else if in.Token != nil {
		token = strings.TrimSpace(*in.Token)
		if len(token) < 8 || len(token) > 4096 || strings.IndexFunc(token, unicode.IsSpace) >= 0 || strings.IndexFunc(token, unicode.IsControl) >= 0 {
			return Status{}, contract.Fail("INVALID_CREDENTIAL", "Provide a non-empty access token without whitespace.", 400)
		}
	}
	if token == "" && in.Expires != nil {
		return Status{}, contract.Fail("INVALID_CREDENTIAL", "Set a token before an expiry.", 400)
	}
	r.Expires = in.Expires
	r.Updated = time.Now().UTC()
	r.Revision++
	r.Ciphertext = nil
	if in.Clear || in.Token != nil {
		r.Invalid = false
	}
	if token != "" {
		nonce := make([]byte, m.aead.NonceSize())
		if _, err = rand.Read(nonce); err != nil {
			return Status{}, unavailable
		}
		r.Ciphertext = m.aead.Seal(nonce, nonce, []byte(token), []byte(r.ID))
	}
	if err = m.store.Save(ctx, r, in.Revision); err != nil {
		return Status{}, err
	}
	if kind == "github" && in.Token != nil && token != "" {
		go m.learnGitHubExpiry(owner, kind, r.Revision, token)
	}
	return status(r, token, time.Now()), nil
}

// Policy narrows the credential chain; no narrowing is defined yet.
type Policy struct{}

// CandidatesFor applies a policy to the credential chain.
func (m *Manager) CandidatesFor(ctx context.Context, owner, provider string, _ Policy) ([]Candidate, error) {
	return m.Candidates(ctx, owner, provider)
}

// Credential providers are isolated; repository owners take precedence.
func (m *Manager) Candidates(ctx context.Context, owner string, provider ...string) ([]Candidate, error) {
	kind := defaultProvider
	if len(provider) > 0 && provider[0] != "" {
		kind = provider[0]
	}
	if !validKind(kind) {
		return nil, contract.Fail("INVALID_CODE_PROVIDER", "Unknown code source.", 400)
	}
	owners := []string{}
	if owner != "" && owner != Global {
		owners = append(owners, owner)
	}
	owners = append(owners, Global)
	out := []Candidate{}
	seen := map[string]bool{}
	for _, who := range owners {
		for _, kind := range []string{kind} {
			r, t, err := m.load(ctx, who, kind)
			if errors.Is(err, unreadable) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if t == "" || (r.Expires != nil && !time.Now().Before(*r.Expires)) || seen[t] {
				continue
			}
			seen[t] = true
			out = append(out, Candidate{t, who, kind, r.Revision})
		}
	}
	// GitHub rejects a revoked token even for public repositories, so anonymous access is tried last.
	if codesources.AllowsAnonymous(kind) {
		out = append(out, Candidate{kind: kind})
	}
	if len(out) == 0 {
		return nil, contract.Fail("GIT_CREDENTIAL_UNAVAILABLE", "Configure an unexpired personal or global code-service credential.", 503)
	}
	return out, nil
}
func (m *Manager) Report(ctx context.Context, c Candidate, invalid bool) {
	if c.Token == "" {
		return
	}
	r, t, err := m.load(ctx, c.owner, c.kind)
	if err != nil || r.Revision != c.revision || t != c.Token || r.Invalid == invalid {
		return
	}
	if r.Revision == 0 {
		m.saveEnvStatus(ctx, c.kind, c.Token, invalid)
		return
	}
	old := r.Revision
	r.Revision++
	r.Invalid = invalid
	r.Updated = time.Now().UTC()
	_ = m.store.Save(ctx, r, old)
}

type Warning struct {
	Kind    string     `json:"kind"`
	State   string     `json:"state"`
	Expires *time.Time `json:"expires_at,omitempty"`
}

func (m *Manager) Warnings(ctx context.Context) []Warning {
	out := []Warning{}
	values, err := m.Status(ctx, Global)
	if err != nil {
		return []Warning{{Kind: defaultProvider, State: "unavailable"}}
	}
	for _, kind := range codesources.Kinds() {
		v, ok := values[kind]
		if !ok {
			continue
		}
		if v.State == "unreadable" || v.State == "expired" || v.State == "invalid" || v.State == "expiring" {
			out = append(out, Warning{kind, v.State, v.Expires})
		}
	}
	return out
}

func (m *Manager) Reset(ctx context.Context) error { return m.store.Clear(ctx) }

// legacyKey is only called when the database has no key yet. Existing databases
// remain authoritative even if an old host file or environment value changes.
func legacyKey(root string) ([]byte, error) {
	if raw := os.Getenv("SOURCEGRAPH_CREDENTIAL_KEY"); raw != "" {
		return base64.StdEncoding.DecodeString(raw)
	}
	path := filepath.Join(root, "code-credentials.key")
	info, e := os.Lstat(path)
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe code credential key permissions")
	}
	return os.ReadFile(path)
}

func envStatusID(kind string) string { return "env-status:" + recordID(Global, kind) }

func envHash(token string) string {
	sum := sha256.Sum256([]byte("env-token\x00" + token))
	return hex.EncodeToString(sum[:])
}

// saveEnvStatus records whether the deployment-environment token was rejected.
func (m *Manager) saveEnvStatus(ctx context.Context, kind, token string, invalid bool) {
	id := envStatusID(kind)
	next := Record{ID: id, Invalid: invalid, EnvHash: envHash(token), Updated: time.Now().UTC()}
	current, err := m.store.Get(ctx, id)
	switch {
	case errors.Is(err, missing):
		next.Revision = 1
		_ = m.store.Save(ctx, next, 0)
	case err == nil:
		next.Revision = current.Revision + 1
		_ = m.store.Save(ctx, next, current.Revision)
	}
}

// Describe names a candidate without its token: source pat or anonymous, and
// whose it is (Global for the site's).
func (c Candidate) Describe() (source, owner string) {
	switch {
	case c.Token == "":
		source = "anonymous"
	default:
		source = "pat"
	}
	return source, c.owner
}

// GitHubUserAPI answers with the token's expiry in a response header.
var GitHubUserAPI = "https://api.github.com/user"

// learnGitHubExpiry asks GitHub for a newly saved token's expiry (the
// GitHub-Authentication-Token-Expiration header) and records it, replacing a
// typed date, so expiry warnings use the real date. It runs after the save
// returns; a token that does not expire or a GitHub that does not answer
// leaves the record as saved. The revision is kept so an open form can still
// save, and the write is skipped when the token changed meanwhile.
func (m *Manager) learnGitHubExpiry(owner, kind string, revision int64, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	expires, err := m.githubTokenExpiry(ctx, token)
	if err != nil {
		slog.Info("github token expiry not read", "component", "credentials", "owner", owner, "error", err)
		return
	}
	if expires == nil {
		slog.Info("github token has no expiry", "component", "credentials", "owner", owner)
		return
	}
	r, current, err := m.load(ctx, owner, kind)
	if err != nil || r.Revision != revision || current != token {
		return
	}
	r.Expires = expires
	if err := m.store.Save(ctx, r, revision); err != nil {
		slog.Info("github token expiry not saved", "component", "credentials", "owner", owner, "error", err)
		return
	}
	slog.Info("github token expiry read from GitHub", "component", "credentials", "owner", owner, "expires_at", expires.Format(time.RFC3339))
}

func (m *Manager) githubTokenExpiry(ctx context.Context, token string) (*time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, GitHubUserAPI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if m.GitHubProxy != nil {
		if proxy := proxyURL(m.GitHubProxy()); proxy != nil {
			transport.Proxy = http.ProxyURL(proxy)
		}
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, errors.New("GitHub unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %d", resp.StatusCode)
	}
	raw := strings.TrimSpace(resp.Header.Get("GitHub-Authentication-Token-Expiration"))
	if raw == "" {
		return nil, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700", time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			t = t.UTC()
			return &t, nil
		}
	}
	return nil, fmt.Errorf("unrecognized expiry %q", raw)
}

// proxyURL picks https_proxy (else all_proxy, http_proxy) from proxy lines.
func proxyURL(env []string) *url.URL {
	values := map[string]string{}
	for _, line := range env {
		if k, v, ok := strings.Cut(line, "="); ok {
			values[strings.ToLower(k)] = v
		}
	}
	for _, key := range []string{"https_proxy", "all_proxy", "http_proxy"} {
		if u, err := url.Parse(values[key]); err == nil && values[key] != "" && u.Host != "" {
			return u
		}
	}
	return nil
}
