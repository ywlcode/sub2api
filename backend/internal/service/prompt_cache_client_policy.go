package service

import (
	"regexp"
	"strings"
)

type PromptCacheClientPolicy struct {
	Mode      string   `json:"mode"`
	Blacklist []string `json:"blacklist"`
	Whitelist []string `json:"whitelist"`
}

func DefaultPromptCacheClientPolicy() *PromptCacheClientPolicy {
	return &PromptCacheClientPolicy{
		Mode:      "blacklist",
		Blacklist: []string{"ZCode", "claude", "Go-http-client", "python-httpx"},
		Whitelist: []string{"codex"},
	}
}

var cacheClientName = regexp.MustCompile(`^(?:@[A-Za-z0-9._+-]+/)?[A-Za-z0-9@._+:-]+/?$`)

func normalizeCacheClientNames(names []string) ([]string, error) {
	if len(names) > 64 {
		return nil, ErrUpstreamChannelValidation
	}
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if len(name) > 80 || !cacheClientName.MatchString(name) {
			return nil, ErrUpstreamChannelValidation
		}
		key := strings.ToLower(strings.TrimSuffix(name, "/"))
		if !seen[key] {
			seen[key] = true
			out = append(out, name)
		}
	}
	return out, nil
}

// An omitted list gets its preset. An explicit empty whitelist opts out of Max.
func (p *PromptCacheClientPolicy) Normalize() error {
	switch p.Mode {
	case "all", "blacklist", "whitelist":
	default:
		return ErrUpstreamChannelValidation
	}
	defaults := DefaultPromptCacheClientPolicy()
	if p.Blacklist == nil {
		p.Blacklist = defaults.Blacklist
	}
	if p.Whitelist == nil {
		p.Whitelist = defaults.Whitelist
	}
	var err error
	p.Blacklist, err = normalizeCacheClientNames(p.Blacklist)
	if err != nil {
		return err
	}
	p.Whitelist, err = normalizeCacheClientNames(p.Whitelist)
	return err
}

// A family name selects all of its known products. A specific product (e.g.
// codex_vscode) or a custom name selects only that product, at any version.
func cacheClientMatches(product, client string, names []string) bool {
	for _, name := range names {
		name = strings.TrimSuffix(name, "/")
		if strings.EqualFold(name, product) || strings.EqualFold(name, client) ||
			(client == "claude_code" && strings.EqualFold(name, "claude")) {
			return true
		}
	}
	return false
}

func (p *PromptCacheClientPolicy) allowsMax(ua string) bool {
	if p == nil {
		p = DefaultPromptCacheClientPolicy()
	}
	switch p.Mode {
	case "all":
		return true
	case "blacklist":
		for product := range userAgentProducts(ua) {
			if cacheClientMatches(product, usageProductClient(product), p.Blacklist) {
				return false
			}
		}
		return true
	case "whitelist":
		product, client := primaryUsageProduct(ua)
		return cacheClientMatches(product, client, p.Whitelist)
	default:
		return false
	}
}
