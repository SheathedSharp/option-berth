package router

import (
	"strings"
)

// Target identifies one upstream service behind the proxy.
type Target string

const (
	TargetBFFStore Target = "bff_store"
	TargetBFFAdmin Target = "bff_admin"
	TargetWebStore Target = "web_store"
	TargetWebAdmin Target = "web_admin"
)

// Targets holds the base URLs configured for each upstream.
type Targets map[Target]string

// RewriteMode describes how the incoming path becomes the upstream path.
type RewriteMode int

const (
	RewriteIdentity RewriteMode = iota
	RewriteStorePrefix
	RewriteAdminPrefix
	RewriteBFFStoreAPI
	RewriteBFFAdminAPI
	RewriteBFFAdminVersion
)

// Rule is one route entry. Exact rules match before prefix rules; rules are
// kept in declaration order so description output matches /routes.
type Rule struct {
	Pattern     string
	Target      Target
	Mode        RewriteMode
	Exact       bool
	Description string
	RewriteTo   string
	Prefix      string
}

// Table is the ordered route table for the edge proxy.
type Table struct {
	Targets Targets
	Rules   []Rule
}

// NewTable builds the canonical Meridian route table.
func NewTable(targets Targets) *Table {
	normalized := Targets{}
	for key, value := range targets {
		normalized[key] = strings.TrimRight(value, "/")
	}
	return &Table{
		Targets: normalized,
		Rules: []Rule{
			{Pattern: "/api/store/", Prefix: "/api/store/", Target: TargetBFFStore, Mode: RewriteBFFStoreAPI, Description: "/api/store/*", RewriteTo: "/api/*"},
			{Pattern: "/api/admin/version", Prefix: "/api/admin/version", Target: TargetBFFAdmin, Mode: RewriteBFFAdminVersion, Exact: true, Description: "/api/admin/version", RewriteTo: "/version"},
			{Pattern: "/api/admin/", Prefix: "/api/admin/", Target: TargetBFFAdmin, Mode: RewriteBFFAdminAPI, Description: "/api/admin/*", RewriteTo: "/api/*"},
			{Pattern: "/store", Prefix: "/store", Target: TargetWebStore, Mode: RewriteStorePrefix, Exact: true, Description: "/store", RewriteTo: ""},
			{Pattern: "/store/", Prefix: "/store/", Target: TargetWebStore, Mode: RewriteStorePrefix, Description: "/store/*", RewriteTo: ""},
			{Pattern: "/admin", Prefix: "/admin", Target: TargetWebAdmin, Mode: RewriteAdminPrefix, Exact: true, Description: "/admin", RewriteTo: ""},
			{Pattern: "/admin/", Prefix: "/admin/", Target: TargetWebAdmin, Mode: RewriteAdminPrefix, Description: "/admin/*", RewriteTo: ""},
			{Pattern: "/", Prefix: "/", Target: TargetWebStore, Mode: RewriteIdentity, Description: "/", RewriteTo: "/"},
		},
	}
}

// Resolution is the matched upstream and rewritten path.
type Resolution struct {
	Rule      Rule
	TargetURL string
	Upstream  Target
	Path      string
	Matched   bool
}

// Match resolves an incoming request path to an upstream target and rewrite.
func (t *Table) Match(path string) Resolution {
	if path == "" {
		path = "/"
	}
	// Exact rules first.
	for _, rule := range t.Rules {
		if rule.Exact && rule.Prefix == path {
			return t.resolve(rule, path)
		}
	}
	for _, rule := range t.Rules {
		if rule.Exact {
			continue
		}
		if strings.HasPrefix(path, rule.Prefix) {
			return t.resolve(rule, path)
		}
	}
	// Catch-all identity rule for any path not otherwise matched.
	fallback := Rule{Pattern: "/", Prefix: "/", Target: TargetWebStore, Mode: RewriteIdentity, Description: "/", RewriteTo: "/"}
	return t.resolve(fallback, path)
}

func (t *Table) resolve(rule Rule, path string) Resolution {
	return Resolution{
		Rule: rule, TargetURL: t.Targets[rule.Target], Upstream: rule.Target,
		Path: RewritePath(rule, path), Matched: true,
	}
}

// RewritePath applies a rule's rewrite mode to an incoming path.
func RewritePath(rule Rule, path string) string {
	switch rule.Mode {
	case RewriteBFFStoreAPI:
		return "/api/" + strings.TrimPrefix(path, "/api/store/")
	case RewriteBFFAdminVersion:
		return "/version"
	case RewriteBFFAdminAPI:
		return "/api/" + strings.TrimPrefix(path, "/api/admin/")
	case RewriteStorePrefix:
		if path == "/store" {
			return "/"
		}
		return strings.TrimPrefix(path, "/store")
	case RewriteAdminPrefix:
		if path == "/admin" {
			return "/"
		}
		return strings.TrimPrefix(path, "/admin")
	default:
		if path == "" {
			return "/"
		}
		return path
	}
}

// Descriptions renders the legacy GET /routes payload entries.
func (t *Table) Descriptions() []map[string]string {
	entries := []struct {
		path   string
		target Target
		suffix string
	}{
		{"/api/store/*", TargetBFFStore, "/api/*"},
		{"/api/admin/version", TargetBFFAdmin, "/version"},
		{"/api/admin/*", TargetBFFAdmin, "/api/*"},
		{"/store", TargetWebStore, ""},
		{"/admin", TargetWebAdmin, ""},
		{"/", TargetWebStore, "/"},
	}
	out := make([]map[string]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, map[string]string{
			"path": entry.path, "target": t.Targets[entry.target] + entry.suffix,
		})
	}
	return out
}

// Upstreams returns every target in a stable order for health aggregation.
func (t *Table) Upstreams() []Target {
	return []Target{TargetBFFStore, TargetBFFAdmin, TargetWebStore, TargetWebAdmin}
}

// BaseURL returns the configured URL for a target.
func (t *Table) BaseURL(target Target) string {
	return t.Targets[target]
}
