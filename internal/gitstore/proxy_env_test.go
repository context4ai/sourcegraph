package gitstore

import (
	"slices"
	"testing"
)

func TestCredentialEnvCarriesProxy(t *testing.T) {
	env := credentialEnv("https://github.com/o/r.git", FetchOptions{ProxyEnv: []string{"https_proxy=http://p:1"}})
	if !slices.Contains(env, "https_proxy=http://p:1") || !slices.Contains(env, "SOURCEGRAPH_GIT_HOST=github.com") {
		t.Fatalf("%v", env)
	}
	if env := credentialEnv("https://git.example.com/o/r.git", FetchOptions{}); slices.ContainsFunc(env, func(v string) bool { return len(v) > 6 && (v[:6] == "https_" || v[:6] == "HTTPS_") }) {
		t.Fatalf("proxy without ProxyEnv: %v", env)
	}
}
