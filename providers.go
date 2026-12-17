package main

import (
	"regexp"
	"sort"
	"strings"
)

// A provider is an upstream OpenAI-compatible endpoint the gateway forwards
// to. The gateway has no list of its own: it reads the providers the hotel
// panel injects into its environment (INJECT_PROVIDER_ENV=true), so a
// provider added in the panel is one redeploy of the gateway away from every
// guest.
type Provider struct {
	Slug    string
	BaseURL string
	Key     string
	Models  []string // the panel's list (<SLUG>_MODELS), used when /models cannot be read
}

// The panel injects only a key for its built-in providers, since their
// address is fixed. This is the same table as the panel's
// backend/lib/builtinProviders.js.
var builtinBaseURL = map[string]string{
	"openai":     "https://api.openai.com/v1",
	"openrouter": "https://openrouter.ai/api/v1",
	"anthropic":  "https://api.anthropic.com/v1",
	"gemini":     "https://generativelanguage.googleapis.com/v1beta/openai",
	"deepseek":   "https://api.deepseek.com/v1",
	"groq":       "https://api.groq.com/openai/v1",
	"xai":        "https://api.x.ai/v1",
	"mistral":    "https://api.mistral.ai/v1",
	"zai":        "https://api.z.ai/api/paas/v4",
}

// A panel slug is the provider's name lowercased with everything but a-z and
// 0-9 removed.
var slugRe = regexp.MustCompile(`^[a-z0-9]+$`)

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			m[kv[:i]] = kv[i+1:]
		}
	}
	return m
}

// loadProviders finds the providers in an environment: every <SLUG>_API_KEY
// with an address, from <SLUG>_BASE_URL or the built-in table.
//
// self is the slug the gateway itself has in the panel (default "hotel"). The
// gateway receives its own provider's variables too, and forwarding to itself
// would be a loop. allow, when not empty, is the only slugs exposed: the
// panel may hold a key the operator does not want every guest to spend.
func loadProviders(env map[string]string, self string, allow []string) map[string]*Provider {
	allowed := map[string]bool{}
	for _, a := range allow {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			allowed[a] = true
		}
	}
	out := map[string]*Provider{}
	for k, key := range env {
		if !strings.HasSuffix(k, "_API_KEY") || strings.TrimSpace(key) == "" {
			continue
		}
		prefix := strings.TrimSuffix(k, "_API_KEY")
		slug := strings.ToLower(prefix)
		if !slugRe.MatchString(slug) || slug == self || slug == "gateway" {
			continue
		}
		if len(allowed) > 0 && !allowed[slug] {
			continue
		}
		base := strings.TrimRight(strings.TrimSpace(env[prefix+"_BASE_URL"]), "/")
		if slug == "openai" {
			// OPENAI_BASE_URL also carries a custom provider's address when no
			// real OpenAI provider claimed the slot. That provider is listed
			// under its own slug already; listing it as "openai" too would
			// send OpenAI model names to it.
			if base != "" && base != builtinBaseURL["openai"] {
				continue
			}
			base = builtinBaseURL["openai"]
		}
		if base == "" {
			base = builtinBaseURL[slug]
		}
		if base == "" {
			continue
		}
		p := &Provider{Slug: slug, BaseURL: base, Key: strings.TrimSpace(key)}
		for _, m := range strings.Split(env[prefix+"_MODELS"], ",") {
			if m = strings.TrimSpace(m); m != "" {
				p.Models = append(p.Models, m)
			}
		}
		out[slug] = p
	}
	return out
}

func sortedSlugs(ps map[string]*Provider) []string {
	s := make([]string, 0, len(ps))
	for k := range ps {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}
