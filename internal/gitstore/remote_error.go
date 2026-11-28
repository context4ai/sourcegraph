package gitstore

import (
	"github.com/context4ai/sourcegraph/internal/contract"
	"log/slog"
	"strings"
)

// Diagnostics are bounded in memory and never included in errors; an
// unclassified failure logs a filtered tail (diagnosticTail).
func remoteFailure(diagnostic, code, message string) error {
	text := strings.ToLower(diagnostic)
	if httpStatus(text, "403") || strings.Contains(text, "not authorized") || strings.Contains(text, "permission denied") {
		return contract.Fail("GIT_ACCESS_DENIED", "Code-service credential cannot access this repository.", 403)
	}
	if strings.Contains(text, "authentication failed") || httpStatus(text, "401") || strings.Contains(text, "invalid token") || strings.Contains(text, "expired token") {
		return contract.Fail("GIT_AUTH_FAILED", "Code-service credential was rejected; update the credential.", 401)
	}
	// Code hosts answer "not found" both for missing repositories and for private
	// ones the credential cannot see, so the message names both causes. An
	// anonymous request the host answers with a credential prompt means the same.
	if httpStatus(text, "404") || strings.Contains(text, "could not read username") || strings.Contains(text, "repository not found") || (strings.Contains(text, "repository '") && strings.Contains(text, "' not found")) {
		return contract.Fail("GIT_REPOSITORY_UNAVAILABLE", "Repository not found, or the code-service credential used cannot see it.", 404)
	}
	slog.Warn("git_remote_failure", "code", code, "detail", diagnosticTail(diagnostic))
	return contract.Fail(code, message, 503)
}

// diagnosticTail is the end of Git's stderr on one line, logged for a failure
// no rule above classifies. Lines that could carry a credential are dropped.
func diagnosticTail(diagnostic string) string {
	var kept []string
	for _, line := range strings.Split(diagnostic, "\n") {
		l := strings.ToLower(line)
		if strings.TrimSpace(line) == "" || strings.Contains(l, "authorization") || strings.Contains(l, "token") || strings.Contains(l, "password") || strings.Contains(l, "@") {
			continue
		}
		kept = append(kept, strings.TrimSpace(line))
	}
	out := strings.Join(kept, " | ")
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	return out
}

func httpStatus(text, code string) bool {
	for _, prefix := range []string{"error: ", "http ", "http/1.1 ", "http/2 "} {
		if strings.Contains(text, prefix+code) {
			return true
		}
	}
	return false
}
