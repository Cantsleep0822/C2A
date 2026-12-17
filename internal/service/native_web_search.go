package service

import (
	"encoding/json"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// A logical turn can span several client receipts and pause_turn. Limits
// belong to that turn, never to an account or an individual HTTP request.
type webSearchPolicy struct {
	maxUses, used int
	blocked       bool
	separateFetch bool
	domains       map[string][]string
	queryHint     string
}

// ValidateWebSearchOptions rejects malformed direct controls at API ingress,
// before opening a conversation or claiming a completed checkpoint.
func ValidateWebSearchOptions(tool map[string]any) error {
	typ, _ := tool["type"].(string)
	if !directWebSearch(typ, tool) {
		return nil
	}
	_, err := newWebSearchPolicy(tool)
	return err
}

func newWebSearchPolicy(tool map[string]any) (*webSearchPolicy, error) {
	maxUses, allow, deny := tool["max_uses"], tool["allowed_domains"], tool["blocked_domains"]
	if maxUses == nil && allow == nil && deny == nil {
		return nil, nil
	}
	p := &webSearchPolicy{}
	if maxUses != nil {
		switch n := maxUses.(type) {
		case json.Number:
			if v, err := strconv.Atoi(string(n)); err == nil {
				p.maxUses = v
			}
		case int:
			p.maxUses = n
		case float64:
			if float64(int(n)) == n {
				p.maxUses = int(n)
			}
		}
		if p.maxUses <= 0 {
			return nil, nativeError(400, "invalid_web_search_options", "web_search max_uses must be a positive integer")
		}
	}
	if allow == nil && deny == nil {
		return p, nil
	}
	if deny != nil {
		if allow != nil {
			return nil, nativeError(400, "invalid_web_search_options", "Use either allowed_domains or blocked_domains for web_search")
		}
		p.blocked, allow = true, deny
	}
	var domains []string
	switch list := allow.(type) {
	case []string:
		domains = list
	case []any:
		domains = make([]string, len(list))
		for i, v := range list {
			domains[i], _ = v.(string)
		}
	}
	if len(domains) == 0 {
		return nil, nativeError(400, "invalid_web_search_options", "web_search domain filters require a nonempty list of sites")
	}
	p.domains = make(map[string][]string, len(domains))
	sites := make([]string, 0, len(domains))
	for _, domain := range domains {
		host, suffix, _ := strings.Cut(domain, "/")
		if len(host) > 253 || !searchHost.MatchString(host) || !searchPath.MatchString(suffix) ||
			strings.Contains("/"+suffix+"/", "/../") || strings.Contains("/"+suffix+"/", "/./") {
			return nil, nativeError(400, "invalid_web_search_options", "Use ASCII domains with optional paths, without schemes, ports, credentials or wildcard hosts")
		}
		host = strings.ToLower(host)
		p.domains[host] = append(p.domains[host], "/"+suffix)
		sites = append(sites, "site:"+domain)
	}
	// Only requests that explicitly scope sources need a query constraint.
	// Validate the actual sources independently before exposing any result.
	if p.blocked {
		p.queryHint = "web_search this turn: include -" + strings.Join(sites, " -") + " in each query. Exclude those sources."
	} else {
		p.queryHint = "web_search this turn: include (" + strings.Join(sites, " OR ") + ") in each query. Use only matching sources."
	}
	return p, nil
}

var (
	searchHost = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)
	searchPath = regexp.MustCompile(`^[a-zA-Z0-9._~*/-]*$`)
)

// A path rule is a prefix. A wildcard spans zero or more path characters.
func matchesSearchPath(value, pattern string) bool {
	prefix, rest, _ := strings.Cut(pattern, "*")
	value, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return false
	}
	for rest != "" {
		var part string
		part, rest, _ = strings.Cut(rest, "*")
		_, value, ok = strings.Cut(value, part)
		if !ok {
			return false
		}
	}
	return true
}

func (p *webSearchPolicy) acceptsURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" || strings.Contains(u.Path, "\\") {
		return false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if !searchHost.MatchString(host) {
		return false
	}
	host = strings.ToLower(host)
	resource := path.Clean("/" + u.Path)
	if resource != "/" && strings.HasSuffix(u.Path, "/") {
		resource += "/"
	}
	for host != "" {
		for _, prefix := range p.domains[host] {
			if matchesSearchPath(resource, prefix) {
				return !p.blocked
			}
		}
		_, host, _ = strings.Cut(host, ".")
	}
	return p.blocked
}

func searchScopeError() error {
	return &NativeError{Status: 422, Code: "native_web_search_scope", NoRetry: true,
		Message: "The hosted browser returned a source outside the requested domain filter or without a verifiable URL. The gateway stopped delivery"}
}

func (p *webSearchPolicy) acceptsCitation(kind, source string) bool {
	switch kind {
	case "char_location", "page_location", "content_block_location", "search_result_location":
		// These refer to document or client-provided content blocks.
		return true
	}
	return p.acceptsURL(source)
}

func (p *webSearchPolicy) checkCitations(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var citations []struct{ Type, URL string }
	if json.Unmarshal(raw, &citations) != nil {
		return searchScopeError()
	}
	for _, c := range citations {
		if !p.acceptsCitation(c.Type, c.URL) {
			return searchScopeError()
		}
	}
	return nil
}

// A hosted search is already running when its SSE arrives. Refuse the
// entire offending result, including its dependent answer, rather than
// stripping source links from an answer based on disallowed pages.
func (p *webSearchPolicy) checkSources(raw json.RawMessage) error {
	var sources []struct{ URL string }
	if json.Unmarshal(raw, &sources) != nil || sources == nil {
		var result struct{ Type, URL string }
		if json.Unmarshal(raw, &result) == nil && (result.Type == "web_search_tool_result_error" ||
			result.Type == "web_fetch_tool_result_error" || result.Type == "web_fetch_result" && p.acceptsURL(result.URL)) {
			return nil
		}
		return searchScopeError()
	}
	for _, source := range sources {
		if !p.acceptsURL(source.URL) {
			return searchScopeError()
		}
	}
	return nil
}
