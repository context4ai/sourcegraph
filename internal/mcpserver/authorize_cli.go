package mcpserver

import "context"

// AuthorizeCLI answers authorize_cli for the connection's caller: a one-time
// code, its expiry, the API base address the caller used (host) and
// exchange_path.
type AuthorizeCLI func(ctx context.Context, client string) (any, error)

type authorizeCLIInput struct {
	Client string `json:"client,omitempty" jsonschema:"Display name of the command line, shown in the token's name, e.g. context."`
}

const authorizeCLIDescription = "Let a command line on this machine call the site's HTTP API as you, read-only: returns a one-time code (single use, valid 10 minutes), host (the API base address this MCP connection uses, the same form as the Sourcegraph CLI's SOURCEGRAPH_URL, e.g. https://example.com/sourcegraph) and exchange_path. Hand code and host to the command line only; it sends POST <host><exchange_path> with {\"code\": ...} and receives a temporary read-only token (expires 3 hours after its last use, at most 24 hours after it was issued) that searches, reads and prepares content but changes nothing else; it then calls the HTTP API below the same host. Requires a personal token in the MCP configuration (LOGIN_REQUIRED without one); a temporary token cannot authorize another."
