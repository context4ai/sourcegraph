package httpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/publicsite"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/context4ai/sourcegraph/internal/sqlstore"
	"github.com/context4ai/sourcegraph/internal/sso"
	"go.mongodb.org/mongo-driver/mongo"
)

// Command-line sign-in (device authorization): the CLI starts a request and
// opens the website, the signed-in user approves it there, and the CLI's poll
// receives a personal API token for that user. The token follows the usual
// personal-token rules (owner's permissions, revocable in User settings).
const (
	cliLoginStart   = Prefix + "/auth/cli/start"
	cliLoginRequest = Prefix + "/auth/cli/request"
	cliLoginApprove = Prefix + "/auth/cli/approve"
	cliLoginPoll    = Prefix + "/auth/cli/poll"
	cliLoginTTL     = 3 * time.Hour
	// CLITokenLifetime is how long a token issued to the CLI stays valid.
	CLITokenLifetime = 90 * 24 * time.Hour
)

func cliLoginRoute(path string) bool {
	return path == cliLoginStart || path == cliLoginRequest || path == cliLoginApprove || path == cliLoginPoll
}

type cliLoginFlow struct {
	ID       string    `bson:"_id"` // "cli:" + sha256(device code)
	Kind     string    `bson:"kind"`
	UserCode string    `bson:"user_code"`
	Client   string    `bson:"client"`
	State    string    `bson:"state"` // pending, approved, denied
	UserID   string    `bson:"user_id,omitempty"`
	From     string    `bson:"from"` // requester address, shown on approval
	Started  time.Time `bson:"started_at"`
	Expires  time.Time `bson:"expires_at"`
}

type cliLogin struct {
	s    *service.Service
	auth *sso.Handler
	// requester is the caller's address as the site sees it (trusted proxies applied).
	requester string
}

func (c cliLogin) flows() (cliFlowStore, bool) {
	if db, ok := c.s.DB.(interface{ AuthDatabase() *mongo.Database }); ok {
		return mongoCLIFlows{db.AuthDatabase().Collection(cliFlowsCollection)}, true
	}
	if db, ok := c.s.DB.(interface{ DocumentDB() *sqlstore.DB }); ok {
		return sqlCLIFlows{db.DocumentDB()}, true
	}
	return nil, false
}

func cliSecret(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// userCode is short and unambiguous to compare by eye: XXXX-XXXX.
func cliUserCode() string {
	const alphabet = "BCDFGHJKLMNPQRSTVWXZ"
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	out := make([]byte, 0, 9)
	for i, v := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, alphabet[int(v)%len(alphabet)])
	}
	return string(out)
}

func cliFlowID(device string) string {
	h := sha256.Sum256([]byte(device))
	return "cli:" + hex.EncodeToString(h[:])
}

func (c cliLogin) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if c.auth == nil {
		writeError(w, "", 404, "SSO_DISABLED", "Sign-in is not configured on this site.")
		return
	}
	flows, ok := c.flows()
	if !ok {
		writeError(w, "", 503, "AUTH_STORAGE_UNAVAILABLE", "Sign-in storage is unavailable.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	var body struct {
		Client     string `json:"client"`
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		Approve    *bool  `json:"approve"`
	}
	if r.Method == "POST" {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&body) != nil {
			writeError(w, "", 400, "INVALID_REQUEST", "Invalid sign-in request.")
			return
		}
	}
	switch r.URL.Path {
	case cliLoginStart:
		if r.Method != "POST" {
			writeError(w, "", 405, "METHOD_NOT_ALLOWED", "Use POST.")
			return
		}
		client := strings.TrimSpace(body.Client)
		if client == "" || len(client) > 64 || strings.ContainsAny(client, "\r\n\x00") {
			client = "command line"
		}
		device, code := cliSecret(32), cliUserCode()
		now := time.Now().UTC()
		flow := cliLoginFlow{ID: cliFlowID(device), Kind: "cli", UserCode: code, Client: client, State: "pending", From: c.requester, Started: now, Expires: now.Add(cliLoginTTL)}
		if err := flows.insert(ctx, flow); err != nil {
			writeError(w, "", 503, "AUTH_STORAGE_UNAVAILABLE", "Sign-in storage is unavailable.")
			return
		}
		origin := strings.TrimSuffix(c.auth.SiteURL(r), publicsite.Base(r))
		writeJSON(w, 200, map[string]any{"device_code": device, "user_code": code, "verification_uri": origin + publicsite.External(r, Prefix+"/cli-login"), "verification_uri_complete": origin + publicsite.External(r, Prefix+"/cli-login") + "?code=" + code, "interval": 2, "expires_in": int(cliLoginTTL.Seconds())})
	case cliLoginPoll:
		if r.Method != "POST" || body.DeviceCode == "" {
			writeError(w, "", 400, "INVALID_REQUEST", "Send the device_code.")
			return
		}
		flow, err := flows.byID(ctx, cliFlowID(body.DeviceCode))
		if errors.Is(err, errCLIFlowMissing) || (err == nil && time.Now().After(flow.Expires)) {
			writeError(w, "", 410, "LOGIN_EXPIRED", "The sign-in request expired; start again.")
			return
		}
		if err != nil {
			writeError(w, "", 503, "AUTH_STORAGE_UNAVAILABLE", "Sign-in storage is unavailable.")
			return
		}
		switch flow.State {
		case "approved":
			// The token is created when it is collected, and handed out once.
			if collected, err := flows.collect(ctx, flow.ID); err != nil || !collected {
				writeError(w, "", 410, "LOGIN_EXPIRED", "The sign-in request expired; start again.")
				return
			}
			key, err := c.auth.IssueAPIKey(ctx, flow.UserID, "CLI · "+flow.Client+" · "+time.Now().Format("01-02"), time.Now().UTC().Add(CLITokenLifetime))
			if err != nil {
				writeError(w, "", 503, "API_KEY_STORAGE_UNAVAILABLE", "The token could not be created; start again.")
				return
			}
			writeJSON(w, 200, map[string]any{"status": "approved", "token": key.Key, "expires_at": key.Expires})
		case "denied":
			_ = flows.remove(ctx, flow.ID)
			writeError(w, "", 403, "LOGIN_DENIED", "The sign-in request was declined.")
		default:
			writeJSON(w, 200, map[string]any{"status": "pending"})
		}
	case cliLoginRequest, cliLoginApprove:
		// The signed-in user (browser session) looks at and decides a request.
		authorized, ok := c.auth.Authorize(w, r, false)
		if !ok {
			return
		}
		user := identity.UserID(authorized.Context())
		code := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("code")))
		if r.Method == "POST" {
			code = strings.ToUpper(strings.TrimSpace(body.UserCode))
		}
		var flow cliLoginFlow
		err := errCLIFlowMissing
		if code != "" {
			flow, err = flows.pendingByCode(ctx, code)
		}
		if errors.Is(err, errCLIFlowMissing) || (err == nil && time.Now().After(flow.Expires)) {
			writeError(w, "", 404, "LOGIN_NOT_FOUND", "This sign-in request does not exist or expired.")
			return
		}
		if err != nil {
			writeError(w, "", 503, "AUTH_STORAGE_UNAVAILABLE", "Sign-in storage is unavailable.")
			return
		}
		if r.URL.Path == cliLoginRequest {
			writeJSON(w, 200, map[string]any{"user_code": flow.UserCode, "client": flow.Client, "from": flow.From, "started_at": flow.Started, "expires_at": flow.Expires})
			return
		}
		if r.Method != "POST" || body.Approve == nil || user == "" {
			writeError(w, "", 400, "INVALID_REQUEST", "Approve or decline the request.")
			return
		}
		state, approver := "denied", ""
		if *body.Approve {
			state, approver = "approved", user
		}
		if decided, err := flows.decide(ctx, flow.ID, state, approver); err != nil || !decided {
			writeError(w, "", 409, "LOGIN_ALREADY_DECIDED", "This sign-in request was already decided.")
			return
		}
		writeJSON(w, 200, map[string]any{"status": state, "client": flow.Client})
	}
}
