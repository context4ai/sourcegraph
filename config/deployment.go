// Package deployment contains non-secret defaults for this distribution.
package deployment

import (
	_ "embed"
	"encoding/json"
	"strings"
)

//go:embed deployment.json
var raw []byte

// CodeSource is a distribution default; token_env names an environment variable, never a token.
// legacy_token_env is an earlier variable name still read when token_env is unset.
type CodeSource struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Username       string `json:"username"`
	TokenEnv       string `json:"token_env"`
	LegacyTokenEnv string `json:"legacy_token_env,omitempty"`
	Anonymous      bool   `json:"anonymous"`
	Editable       bool   `json:"editable"`
}

type Defaults struct {
	SSO struct {
		Issuer          string `json:"issuer"`
		Endpoints       string `json:"endpoints"`
		ClientID        string `json:"client_id"`
		RegistrationURL string `json:"registration_url"`
	} `json:"sso"`
	CodeSources       []CodeSource      `json:"code_sources"`
	CodeSourceAliases map[string]string `json:"code_source_aliases"`
	ExampleRepo       string            `json:"example_repo"`
	PublicURL         string            `json:"public_url"`
	// The website's sites; the rest of the profile is read by the website and
	// the CLI build.
	Sites []struct {
		ID      string   `json:"id"`
		URL     string   `json:"url"`
		Aliases []string `json:"aliases,omitempty"`
	} `json:"sites"`
}

// SiteAddresses are the API base addresses of every configured site, aliases
// included (the CLI's SOURCEGRAPH_URL form, without a trailing slash).
func (d Defaults) SiteAddresses() []string {
	var out []string
	for _, s := range d.Sites {
		for _, raw := range append([]string{s.URL}, s.Aliases...) {
			if raw != "" {
				out = append(out, strings.TrimSuffix(raw, "/"))
			}
		}
	}
	return out
}

func Load() Defaults {
	var value Defaults
	if err := json.Unmarshal(raw, &value); err != nil {
		panic("invalid deployment defaults")
	}
	return value
}
