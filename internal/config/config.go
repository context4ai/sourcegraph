package config

import (
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/publicsite"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// JSON avoids a second configuration parser; credentials are not part of this file.
type Config struct {
	SSO                    sso.Config `json:"sso"`
	WebsitePublicRead      bool       `json:"website_public_read"`
	WebsitePublicPrepare   bool       `json:"website_public_prepare"` // deprecated: anonymous mutations are always denied
	MongoDBURI             string     `json:"database_url"`
	ListenHost             string     `json:"listen_host"`
	Port                   int        `json:"port"`
	DataRoot               string     `json:"data_root"`
	Site                   string     `json:"site"`
	RequestTimeoutSeconds  int        `json:"request_timeout_seconds"`
	ShutdownTimeoutSeconds int        `json:"shutdown_timeout_seconds"`
	MaxBodyBytes           int64      `json:"max_body_bytes"`
	// MaxBlobBytes bounds one raw blob read (POST /v1/repo/blob, and each
	// file of /v1/repo/blobs); larger files answer 413 FILE_TOO_LARGE.
	MaxBlobBytes int64 `json:"max_blob_bytes,omitempty"`
	// CodeSources overrides code source fields at startup; set fields are read-only on the website.
	CodeSources map[string]codesources.Override `json:"code_sources"`
	// PublicSites adds entry points served at origin+base+"/sourcegraph"; empty keeps one site.
	PublicSites []publicsite.Site `json:"public_sites"`
	// TrustedProxyCIDRs names gateways whose X-Forwarded-For identifies anonymous clients.
	TrustedProxyCIDRs []string `json:"trusted_proxy_cidrs"`
	// PublicPath is the external path prefix of all pages, APIs and MCP: empty
	// serves at the site root; "/sourcegraph" serves below it.
	PublicPath string `json:"public_path"`
	// MultiInstance is the desired coordination mode reported by this
	// instance; the effective mode is the one recorded in the database.
	MultiInstance bool `json:"multi_instance"`
	// ReadOnly freezes the site (for example before its data moves):
	// control-data changes are rejected; queries, MCP and sign-in keep working.
	ReadOnly bool `json:"read_only"`
	// PreferredSite is the address of the site new repositories should be
	// registered on instead; registration still succeeds here, with a
	// SITE_RECOMMENDED warning.
	PreferredSite string `json:"preferred_site,omitempty"`
	// ForwardHosts sends all traffic for a host to another site unchanged,
	// e.g. a second domain in front of the same site.
	ForwardHosts []ForwardHost `json:"forward_hosts,omitempty"`
	// Proxied is set at startup when a local ingress proxy (service mesh) forwards
	// every request to a loopback listener.
	Proxied bool `json:"-"`
}

// ForwardHost names a host this service answers for by forwarding every
// request to Upstream (an https origin without a path).
type ForwardHost struct {
	Host     string `json:"host"`
	Upstream string `json:"upstream"`
}

func Defaults() Config {
	return Config{WebsitePublicRead: true, ListenHost: "::", Port: 8080, DataRoot: "/data", Site: "default", RequestTimeoutSeconds: 30, ShutdownTimeoutSeconds: 15, MaxBodyBytes: 65536, MaxBlobBytes: DefaultMaxBlobBytes}
}

// DefaultMaxBlobBytes is the raw blob read limit unless configured.
const DefaultMaxBlobBytes = 8 << 20

func Load(path string) (Config, error) {
	c := Defaults()
	f, err := os.Open(path)
	if err != nil {
		return c, fmt.Errorf("read service configuration: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil {
		return c, fmt.Errorf("read service configuration: %w", err)
	}
	if len(data) > 65536 {
		return c, fmt.Errorf("configuration exceeds 64 KiB")
	}
	if err = contract.DecodeObject(data, &c); err != nil {
		return c, fmt.Errorf("invalid configuration: %w", err)
	}
	return c, c.Validate()
}
func (c Config) Validate() error {
	if e := c.SSO.Validate(); e != nil {
		return e
	}
	if e := codesources.Validate(c.CodeSources); e != nil {
		return e
	}
	if e := publicsite.Validate(c.PublicSites); e != nil {
		return e
	}
	if e := validateForwardHosts(c.ForwardHosts); e != nil {
		return e
	}
	if c.PublicPath != "" && c.PublicPath != "/sourcegraph" {
		return fmt.Errorf("public_path must be empty or /sourcegraph")
	}
	if len(c.TrustedProxyCIDRs) > 32 {
		return fmt.Errorf("at most 32 trusted_proxy_cidrs are supported")
	}
	for _, cidr := range c.TrustedProxyCIDRs {
		if p, e := netip.ParsePrefix(cidr); e != nil || p != p.Masked() {
			return fmt.Errorf("trusted_proxy_cidrs requires canonical CIDR prefixes")
		}
	}
	if c.ListenHost != "127.0.0.1" && c.ListenHost != "0.0.0.0" && c.ListenHost != "::1" && c.ListenHost != "::" {
		return fmt.Errorf("listen_host must be a supported bind address")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port")
	}
	if !filepath.IsAbs(c.DataRoot) || filepath.Clean(c.DataRoot) == "/" {
		return fmt.Errorf("data_root must be an absolute non-root directory")
	}
	if c.RequestTimeoutSeconds < 1 || c.RequestTimeoutSeconds > 120 {
		return fmt.Errorf("invalid request timeout")
	}
	if c.ShutdownTimeoutSeconds < 1 || c.ShutdownTimeoutSeconds > 120 {
		return fmt.Errorf("invalid shutdown timeout")
	}
	if c.MaxBlobBytes < 1<<20 || c.MaxBlobBytes > 16<<20 {
		return fmt.Errorf("max_blob_bytes must be in 1 MiB..16 MiB")
	}
	if c.MaxBodyBytes < 1 || c.MaxBodyBytes > 65536 {
		return fmt.Errorf("max_body_bytes must be in 1..65536")
	}
	return nil
}

// TrustedProxies returns the validated trusted_proxy_cidrs. Behind a local
// ingress proxy (Proxied) loopback is trusted too: the client is then the
// right-most X-Forwarded-For hop outside the trusted ranges.
func (c Config) TrustedProxies() []netip.Prefix {
	var out []netip.Prefix
	for _, cidr := range c.TrustedProxyCIDRs {
		if p, e := netip.ParsePrefix(cidr); e == nil {
			out = append(out, p)
		}
	}
	if c.Proxied {
		out = append(out, netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128"))
	}
	return out
}
func (c Config) RequestTimeout() time.Duration {
	return time.Duration(c.RequestTimeoutSeconds) * time.Second
}

var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func validateForwardHosts(routes []ForwardHost) error {
	if len(routes) > 16 {
		return fmt.Errorf("at most 16 forward_hosts are supported")
	}
	seen := map[string]bool{}
	for _, r := range routes {
		if !hostName.MatchString(r.Host) || seen[r.Host] {
			return fmt.Errorf("forward_hosts host must be a unique lowercase host name without port, got %q", r.Host)
		}
		seen[r.Host] = true
		u, err := url.Parse(r.Upstream)
		if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil || u.Fragment != "" {
			return fmt.Errorf("forward_hosts upstream must be an https origin without a path, got %q", r.Upstream)
		}
		if strings.EqualFold(u.Hostname(), r.Host) {
			return fmt.Errorf("forward_hosts upstream must not be the host itself: %q", r.Host)
		}
	}
	return nil
}
