package contract

import (
	"errors"
	"fmt"
	"strings"
)

// Error carries only safe public information, never raw Git stderr or a local path.
type Error struct {
	Code           string
	Message        string
	HTTPStatus     int
	Retryable      bool
	SuggestedQuery string
	QueryFragment  string
	// RetryAfterSeconds is sent as Retry-After when positive.
	RetryAfterSeconds int
	// Detail adds fields to the error response (Detail), such as the scope
	// of a limit that was reached.
	Detail map[string]string
	// Warning marks a refusal caused only by what the caller named, such as a
	// repository with no record: logged and counted as a warning, not as a
	// service error. It is never sent to the caller.
	Warning bool `json:"-"`
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// NotRegistered is the refusal for a repository name that has no record. A
// registered repository hidden from the caller gets the same response through
// Fail, which stays an error in logs and statistics.
func NotRegistered() error {
	return &Error{Code: "REPOSITORY_NOT_FOUND", Message: "Repository is not registered.", HTTPStatus: 404, Warning: true}
}

// SignInRequired is the refusal for an anonymous caller naming a registered
// repository that is not public. It says so (rather than "not registered") so
// callers know to sign in or pass a personal token, and names managers who can
// help. A warning: nothing failed on the service side.
func SignInRequired(repo, connectURL string, managers []string) error {
	msg := repo + " is registered but not public. Sign in on the website, or pass a personal token to MCP/HTTP (" + connectURL + ")."
	if len(managers) > 0 {
		msg += " Repository managers who can make it public: " + strings.Join(managers, ", ") + "."
	}
	return &Error{Code: "REPOSITORY_SIGN_IN_REQUIRED", Message: msg, HTTPStatus: 401, Warning: true}
}

// OutsideTokenScope is the refusal for a personal token whose tag or public
// scope leaves the named repository out. A warning, like SignInRequired.
func OutsideTokenScope(repo, settingsURL string) error {
	return &Error{Code: "REPOSITORY_OUTSIDE_TOKEN_SCOPE", Message: repo + " is outside this token's visibility scope (tags or public repositories). Change the token's scope in user settings (" + settingsURL + ") or use another token.", HTTPStatus: 403, Warning: true}
}

// IsWarning reports whether err is a caller-side refusal counted as a warning.
func IsWarning(err error) bool {
	var ce *Error
	return errors.As(err, &ce) && (ce.Warning || callerInputCodes[ce.Code])
}

// IsCallerCode reports whether code is a refusal caused only by the request,
// for per-item errors that carry a code without a *Error.
func IsCallerCode(code string) bool { return callerInputCodes[code] }

// callerInputCodes are refusals caused only by what the caller asked for (an
// abbreviated SHA, a directory read as a file, a missing path, an invalid
// pattern, repository name, revision or line range, a commit outside
// retention, a start line past the end of the file, too many batch items, a
// batch whose content budget is spent): warnings, so the error rate reflects
// failures of the service. REVISION_NOT_FOUND is not one: an eligible commit
// missing from local Git is a storage fault.
var callerInputCodes = map[string]bool{
	"SHORT_SHA_UNSUPPORTED": true, "NOT_A_FILE": true, "FILE_NOT_FOUND": true,
	"INVALID_PATTERN": true, "REVISION_NOT_ELIGIBLE": true, "INVALID_REPO": true,
	"INVALID_REVISION": true, "INVALID_LINE_RANGE": true, "LINE_RANGE_NOT_SATISFIABLE": true,
	"INVALID_READ_ITEMS": true, "READ_BUDGET_EXCEEDED": true,
	"DIFF_TOO_LARGE": true, "FILE_TOO_LARGE": true, "DIRECTORY_LIMIT": true, "NOT_A_DIRECTORY": true,
	"BINARY_FILE": true,
}

func Fail(code, message string, status int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status}
}

// FailRetryAfter is a retryable refusal with a known earliest retry time.
func FailRetryAfter(code, message string, status, seconds int) error {
	return &Error{Code: code, Message: message, HTTPStatus: status, Retryable: true, RetryAfterSeconds: seconds}
}

// ServedHead explains that a branch (or default-branch) request was answered
// from the branch's newest fully indexed head because its latest head is still
// being indexed. Requests for an exact commit are never substituted.
// Its JSON is PascalCase like the query API (search Meta, read, list, diff);
// snake_case responses use View.
type ServedHead struct {
	Branch string
	// Latest is the branch's newest synchronized head (not ready yet).
	Latest string
	// Served is the commit that answered the request.
	Served string
	Note   string
}

// ServedHeadView is ServedHead for snake_case responses (resolve, plugins, MCP JSON).
type ServedHeadView struct {
	Branch string `json:"branch"`
	Latest string `json:"latest"`
	Served string `json:"served"`
	Note   string `json:"note"`
}

// View returns h for snake_case responses; nil stays nil.
func (h *ServedHead) View() *ServedHeadView {
	if h == nil {
		return nil
	}
	return &ServedHeadView{Branch: h.Branch, Latest: h.Latest, Served: h.Served, Note: h.Note}
}
