package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// Temporary command-line tokens (sso/cli_tokens.go): the MCP tool
// authorize_cli returns a one-time code and this site's addresses; the
// command line exchanges the code here, without signing in, for a temporary
// read-only personal token.
const (
	cliTokenExchange = Prefix + cliExchangePath
	// cliExchangePath is the exchange below the API base address (host).
	cliExchangePath = "/auth/cli/exchange"
)

// readOnlyRoute lists what a read-only token may call: retrieval, MCP (whose
// connection offers only retrieval and content preparation) and content
// preparation (the handler checks kind=content).
func readOnlyRoute(r *http.Request) bool {
	return retrievalRoute(r) || r.URL.Path == Prefix+"/mcp" || (r.Method == "POST" && r.URL.Path == Prefix+"/api/admin/v1/repo/prepare")
}

const siteFrozen = "This site is read-only while it moves to its new address; changes are not accepted here."

func tokenReadOnly() error {
	return contract.Fail("TOKEN_READ_ONLY", "This temporary token is read-only: it may search, read and prepare content only.", 403)
}

// limitActor is whom request limits count: a read-only token counts with its
// owner, so several temporary tokens do not multiply the owner's limits.
func limitActor(ctx context.Context) string {
	if identity.ReadOnlyToken(ctx) {
		return "sso:" + identity.UserID(ctx)
	}
	return identity.Actor(ctx)
}

type cliHostKey struct{}

// withCLIHost records the API base address (the CLI's SOURCEGRAPH_URL form)
// the request came in on; authorize_cli returns it as host.
func withCLIHost(ctx context.Context, base string) context.Context {
	return context.WithValue(ctx, cliHostKey{}, base)
}

// cliHost is the API base the caller used. own is the base this site's
// trusted configuration gives the request (origin plus external route
// prefix). A request forwarded from another address of this deployment —
// forward_hosts sets X-Forwarded-Host to the host the caller used — answers
// with that address instead, but only when a trusted proxy (loopback or
// trusted_proxy_cidrs) delivered it and the address, with own's path, is one
// of the deployment's configured sites (known): a client cannot make the
// command line send its code anywhere else. X-Forwarded-Proto is not read:
// the forwarding site itself is reached over plain HTTP from its entry,
// and every configured site address is https. Otherwise own.
func cliHost(r *http.Request, own string, proxies []netip.Prefix, known []string) string {
	own = strings.TrimSuffix(own, "/")
	forwarded := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Host")))
	if forwarded == "" || strings.ContainsAny(forwarded, ",/ ") || len(r.Header.Values("X-Forwarded-Host")) != 1 {
		return own
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !(peer.Unmap().IsLoopback() || trustedProxy(peer, proxies)) {
		return own
	}
	u, err := url.Parse(own)
	if err != nil {
		return own
	}
	candidate := "https://" + forwarded + u.Path
	for _, k := range known {
		if candidate == k {
			return candidate
		}
	}
	return own
}

// authorizeCLI answers the MCP tool for an authenticated personal token.
func authorizeCLI(ctx context.Context, auth *sso.Handler, limits *websiteLimits, log *slog.Logger, c config.Config, client string) (any, error) {
	if c.ReadOnly {
		return nil, contract.Fail("SITE_FROZEN", siteFrozen, 503)
	}
	if auth == nil || identity.UserID(ctx) == "" {
		return nil, contract.Fail("LOGIN_REQUIRED", "Authorizing a command line requires a personal token: sign in on the website, create a personal token in user settings, and send it from your MCP configuration as the header Authorization: Bearer <token>.", 401)
	}
	if identity.ReadOnlyToken(ctx) {
		return nil, tokenReadOnly()
	}
	// Counted per user: several personal tokens do not multiply the limit.
	if !limits.allow("sso:"+identity.UserID(ctx), "authorize-cli", 30, 3000) {
		return nil, contract.FailRetryAfter("RATE_LIMITED", "Too many authorizations; retry after one minute.", 429, 60)
	}
	ctx, err := recheck(ctx)
	if err != nil {
		return nil, err
	}
	grant, err := auth.AuthorizeCLI(ctx, client)
	switch {
	case errors.Is(err, sso.ErrTokenReadOnly):
		return nil, tokenReadOnly()
	case errors.Is(err, sso.ErrTemporaryKeyLimit):
		return nil, contract.Fail("TEMPORARY_TOKEN_LIMIT", "You already hold the maximum number of temporary tokens; revoke one in User settings or wait until one expires.", 429)
	case errors.Is(err, sso.ErrNotFound):
		return nil, contract.Fail("AUTHENTICATION_REQUIRED", "The token is no longer valid.", 401)
	case err != nil:
		return nil, contract.Fail("AUTH_STORAGE_UNAVAILABLE", "Authentication storage is unavailable; retry.", 503)
	}
	host, _ := ctx.Value(cliHostKey{}).(string)
	log.Info("cli_token_authorized", "user", grant.UserID, "parent_id", grant.ParentID, "client", grant.Client, "code", grant.Digest)
	return map[string]any{"code": grant.Code, "expires_at": grant.Expires, "host": host, "exchange_path": cliExchangePath}, nil
}

// cliExchange serves POST /auth/cli/exchange {code}.
func cliExchange(w http.ResponseWriter, r *http.Request, auth *sso.Handler, log *slog.Logger, readOnly bool, from string) {
	w.Header().Set("Cache-Control", "no-store")
	if readOnly {
		// The freeze wraps the site outside this handler; apply it here too.
		writeError(w, "", 503, "SITE_FROZEN", siteFrozen)
		return
	}
	if auth == nil {
		writeError(w, "", 404, "SSO_DISABLED", "Sign-in is not configured on this site.")
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		writeError(w, "", 405, "METHOD_NOT_ALLOWED", "Use POST.")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	decoder.DisallowUnknownFields()
	var trailing any
	if decoder.Decode(&body) != nil || body.Code == "" || decoder.Decode(&trailing) != io.EOF {
		writeError(w, "", 400, "INVALID_REQUEST", "Send the code returned by authorize_cli.")
		return
	}
	key, err := auth.ExchangeCLICode(r.Context(), body.Code)
	switch {
	case errors.Is(err, sso.ErrInvalidCLICode):
		writeError(w, "", 400, "INVALID_CODE", "The code is unknown, used or expired; call authorize_cli again.")
		return
	case errors.Is(err, sso.ErrTemporaryKeyLimit):
		writeError(w, "", 429, "TEMPORARY_TOKEN_LIMIT", "You already hold the maximum number of temporary tokens; revoke one in User settings or wait until one expires.")
		return
	case err != nil:
		writeError(w, "", 503, "API_KEY_STORAGE_UNAVAILABLE", "The token could not be created; retry with a new code.")
		return
	}
	log.Info("cli_token_exchanged", "user", key.UserID, "token_id", key.ID, "from", from)
	tags := key.Tags
	if tags == nil {
		tags = []string{}
	}
	writeJSON(w, 200, map[string]any{"token": key.Key, "expires_at": key.Expires, "max_expires_at": key.MaxExpires, "idle_seconds": int(sso.TemporaryKeyIdle.Seconds()), "scope": map[string]any{"tags": tags, "exclude_public": key.ExcludePublic}})
}
