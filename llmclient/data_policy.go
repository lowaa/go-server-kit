package llmclient

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// DataPolicy is which of OpenRouter's providers a request may be routed
// to, by how they handle what they are sent. It is sent with every request
// (OpenRouter's "provider" preferences), so OpenRouter refuses rather than
// routes a request no allowed provider can serve: there is no fallback to a
// provider outside the policy.
//
// See https://openrouter.ai/docs/guides/routing/provider-selection and
// https://openrouter.ai/docs/guides/features/zdr.
type DataPolicy struct {
	// ZeroDataRetention routes only to endpoints OpenRouter lists as
	// retaining nothing ("zdr"), which also rules out training.
	ZeroDataRetention bool
	// DenyDataCollection routes only to providers that neither store nor
	// train on requests ("data_collection": "deny").
	DenyDataCollection bool
	// Providers, unless empty, are the only provider slugs ("only") a
	// request may reach, e.g. "azure" (every Azure region) or "azure/eu".
	Providers []string
}

// StrictDataPolicy is the strictest policy: zero data retention, no data
// collection, and only the given providers.
func StrictDataPolicy(providers ...string) *DataPolicy {
	return &DataPolicy{ZeroDataRetention: true, DenyDataCollection: true, Providers: providers}
}

// Strict is whether every restriction is on: an allow-list as well as zero
// retention and no collection.
func (p *DataPolicy) Strict() bool {
	return p != nil && p.ZeroDataRetention && p.DenyDataCollection && len(p.Providers) > 0
}

func (p *DataPolicy) clone() *DataPolicy {
	if p == nil {
		return nil
	}
	c := *p
	c.Providers = slices.Clone(p.Providers)
	return &c
}

// String is the policy in OpenRouter's terms, for logs and errors.
func (p *DataPolicy) String() string {
	if p == nil || (!p.ZeroDataRetention && !p.DenyDataCollection && len(p.Providers) == 0) {
		return "none"
	}
	var parts []string
	if p.ZeroDataRetention {
		parts = append(parts, "zdr")
	}
	if p.DenyDataCollection {
		parts = append(parts, "data_collection=deny")
	}
	if len(p.Providers) > 0 {
		parts = append(parts, "only="+strings.Join(p.Providers, ","))
	}
	return strings.Join(parts, " ")
}

// providerSlugRe is what OpenRouter's provider slugs look like: a lower
// case name, optionally narrowed to one endpoint by "/variant" (a region or
// tier), e.g. "azure" or "azure/eu".
var providerSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)?$`)

// Validate refuses a policy OpenRouter would misread: an allow-list entry
// that isn't a provider slug, or one listed twice.
func (p *DataPolicy) Validate() error {
	if p == nil {
		return nil
	}
	for i, s := range p.Providers {
		if len(s) > 64 || !providerSlugRe.MatchString(s) {
			return fmt.Errorf("llmclient: data policy: %q is not a provider slug (lower case, e.g. \"azure\" or \"azure/eu\")", s)
		}
		if slices.Contains(p.Providers[:i], s) {
			return fmt.Errorf("llmclient: data policy: provider %q is listed twice", s)
		}
	}
	return nil
}

// openRouterProviderPrefs is the request's "provider" object -- only the
// fields DataPolicy sets.
type openRouterProviderPrefs struct {
	ZDR            bool     `json:"zdr,omitempty"`
	DataCollection string   `json:"data_collection,omitempty"`
	Only           []string `json:"only,omitempty"`
	// RequireParameters routes only to providers that support every
	// parameter of the request, "tools" included: without it OpenRouter
	// may pick one that ignores them.
	RequireParameters bool `json:"require_parameters,omitempty"`
}

func (p *DataPolicy) providerPrefs() *openRouterProviderPrefs {
	if p.String() == "none" {
		return nil
	}
	prefs := &openRouterProviderPrefs{ZDR: p.ZeroDataRetention, Only: p.Providers}
	if p.DenyDataCollection {
		prefs.DataCollection = "deny"
	}
	return prefs
}

// ErrNoProviderForDataPolicy is OpenRouter finding no provider that both
// serves the model and meets the request's DataPolicy. Nothing was sent to
// a provider. It is not transient: the policy, the allow-list or the model
// must change.
var ErrNoProviderForDataPolicy = errors.New("llmclient: no provider serves the model under the data policy")

// DataPolicyError is ErrNoProviderForDataPolicy for one model and policy.
// It wraps the ProviderError OpenRouter answered with.
type DataPolicyError struct {
	Model    string
	Policy   string
	Provider *ProviderError
}

func (e *DataPolicyError) Error() string {
	return fmt.Sprintf("%s (model %s, data policy %s; or the model isn't on OpenRouter): %v",
		ErrNoProviderForDataPolicy, e.Model, e.Policy, e.Provider)
}

func (e *DataPolicyError) Is(target error) bool { return target == ErrNoProviderForDataPolicy }

func (e *DataPolicyError) Unwrap() error { return e.Provider }
