package schema

import (
	"fmt"
	"path"
	"strings"
)

// PolicyMode controls how strictly a package path is checked.
type PolicyMode string

const (
	// PolicyStandard runs standard borrow checking without forbidding raw Go
	// pointers, unsafe, or unannotated imports.
	PolicyStandard PolicyMode = "standard"
	// PolicyStrict enforces borrow checking with strict defaults:
	// strict_drops, forbid_unsafe, forbid_raw_pointers, and
	// forbid_unannotated_imports all default to true unless explicitly set false.
	PolicyStrict PolicyMode = "strict"
	// PolicyDisabled exempts matching package paths from borrow checking
	// (intended for audited low-level packages such as arenas or FFI layers).
	PolicyDisabled PolicyMode = "disabled"
)

// IsValid reports whether m is a recognized policy mode.
func (m PolicyMode) IsValid() bool {
	switch m {
	case PolicyStandard, PolicyStrict, PolicyDisabled:
		return true
	default:
		return false
	}
}

// PolicyRule defines path-scoped enforcement rules declared via `[[policies]]`
// (TOML) or `policies:` (YAML) in a schema file.
type PolicyRule struct {
	Paths                    []string
	Mode                     PolicyMode
	StrictDrops              *bool
	ForbidUnsafe             *bool
	ForbidReflect            *bool
	ForbidRawPointers        *bool
	ForbidUnannotatedImports *bool
	Doc                      string
}

// EffectivePolicy is the resolved policy applied to a single Go package path.
type EffectivePolicy struct {
	Mode                     PolicyMode
	StrictDrops              bool
	ForbidUnsafe             bool
	ForbidReflect            bool
	ForbidRawPointers        bool
	ForbidUnannotatedImports bool
}

// HasPackage reports whether pkgPath has any ownership entries registered in r.
func (r *Registry) HasPackage(pkgPath string) bool {
	_, ok := r.packages[pkgPath]
	return ok
}

// Policies returns a defensive copy of all policy rules registered in r.
func (r *Registry) Policies() []PolicyRule {
	out := make([]PolicyRule, len(r.policies))
	for i, pr := range r.policies {
		out[i] = clonePolicyRule(pr)
	}
	return out
}

// ResolvePolicy evaluates all registered policy rules in order for pkgPath.
// Later matching rules override earlier ones, allowing broad strict policies
// with explicit, auditable carve-outs (e.g., mode = "disabled" for arenas).
//
// When a matching rule omits mode (Mode == ""), it patches only the boolean
// fields explicitly set on that rule, preserving all other settings inherited
// from earlier rules. When a matching rule specifies mode explicitly, it starts
// from that mode's defaults and then applies any boolean overrides set on the
// rule.
func (r *Registry) ResolvePolicy(pkgPath string, defaultStrictDrops bool) EffectivePolicy {
	eff := EffectivePolicy{
		Mode:        PolicyStandard,
		StrictDrops: defaultStrictDrops,
	}
	if r == nil {
		return eff
	}

	for _, rule := range r.policies {
		if !ruleMatchesPath(rule.Paths, pkgPath) {
			continue
		}
		switch rule.Mode {
		case "":
			if eff.Mode != PolicyDisabled {
				applyBoolOverrides(&eff, rule)
			}
		case PolicyDisabled:
			eff = EffectivePolicy{Mode: PolicyDisabled}
		case PolicyStrict:
			eff = EffectivePolicy{
				Mode:                     PolicyStrict,
				StrictDrops:              true,
				ForbidUnsafe:             true,
				ForbidReflect:            false,
				ForbidRawPointers:        true,
				ForbidUnannotatedImports: true,
			}
			applyBoolOverrides(&eff, rule)
		case PolicyStandard:
			eff = EffectivePolicy{
				Mode:        PolicyStandard,
				StrictDrops: defaultStrictDrops,
			}
			applyBoolOverrides(&eff, rule)
		}
	}
	return eff
}

func applyBoolOverrides(eff *EffectivePolicy, rule PolicyRule) {
	if rule.StrictDrops != nil {
		eff.StrictDrops = *rule.StrictDrops
	}
	if rule.ForbidUnsafe != nil {
		eff.ForbidUnsafe = *rule.ForbidUnsafe
	}
	if rule.ForbidReflect != nil {
		eff.ForbidReflect = *rule.ForbidReflect
	}
	if rule.ForbidRawPointers != nil {
		eff.ForbidRawPointers = *rule.ForbidRawPointers
	}
	if rule.ForbidUnannotatedImports != nil {
		eff.ForbidUnannotatedImports = *rule.ForbidUnannotatedImports
	}
}

func ruleMatchesPath(patterns []string, pkgPath string) bool {
	for _, pat := range patterns {
		if matchPolicyPath(pat, pkgPath) {
			return true
		}
	}
	return false
}

// matchPolicyPath matches a Go package import path against a policy glob:
//   - "**" matches any path
//   - "prefix/**" matches "prefix" itself and any subpackage under "prefix/"
//   - "**/suffix" matches "suffix" and any path ending with "/suffix"
//   - "prefix/**/suffix" matches zero or more intermediate segments
//   - Otherwise falls back to path.Match (single-segment '*' / '?')
func matchPolicyPath(pattern, pkgPath string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == "**" || pattern == pkgPath {
		return true
	}
	if strings.Contains(pattern, "**") {
		patSegs := strings.Split(pattern, "/")
		pathSegs := strings.Split(pkgPath, "/")
		return matchSegments(patSegs, pathSegs)
	}
	ok, err := path.Match(pattern, pkgPath)
	return err == nil && ok
}

func matchSegments(patSegs, pathSegs []string) bool {
	if len(patSegs) == 0 {
		return len(pathSegs) == 0
	}
	if patSegs[0] == "**" {
		// "**" matches zero or more path segments.
		if matchSegments(patSegs[1:], pathSegs) {
			return true
		}
		if len(pathSegs) > 0 {
			return matchSegments(patSegs, pathSegs[1:])
		}
		return false
	}
	if len(pathSegs) == 0 {
		return false
	}
	ok, err := path.Match(patSegs[0], pathSegs[0])
	if err != nil || !ok {
		return false
	}
	return matchSegments(patSegs[1:], pathSegs[1:])
}

func decodePolicies(v any) ([]PolicyRule, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("policies must be an array of tables")
	}
	rules := make([]PolicyRule, 0, len(arr))
	for i, item := range arr {
		tbl, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("policies[%d] must be a table", i)
		}
		pr, err := decodePolicyRule(i, tbl)
		if err != nil {
			return nil, err
		}
		rules = append(rules, pr)
	}
	return rules, nil
}

func decodePolicyRule(idx int, raw map[string]any) (PolicyRule, error) {
	var pr PolicyRule
	for k, v := range raw {
		switch k {
		case "paths":
			arr, ok := v.([]any)
			if !ok {
				return pr, fmt.Errorf("policies[%d].paths must be an array of strings", idx)
			}
			pr.Paths = make([]string, 0, len(arr))
			for j, item := range arr {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return pr, fmt.Errorf("policies[%d].paths[%d] must be a non-empty string", idx, j)
				}
				pr.Paths = append(pr.Paths, s)
			}
		case "mode":
			s, ok := v.(string)
			if !ok {
				return pr, fmt.Errorf("policies[%d].mode must be a string", idx)
			}
			pr.Mode = PolicyMode(s)
		case "strict_drops":
			b, ok := v.(bool)
			if !ok {
				return pr, fmt.Errorf("policies[%d].strict_drops must be a bool", idx)
			}
			pr.StrictDrops = &b
		case "forbid_unsafe":
			b, ok := v.(bool)
			if !ok {
				return pr, fmt.Errorf("policies[%d].forbid_unsafe must be a bool", idx)
			}
			pr.ForbidUnsafe = &b
		case "forbid_reflect":
			b, ok := v.(bool)
			if !ok {
				return pr, fmt.Errorf("policies[%d].forbid_reflect must be a bool", idx)
			}
			pr.ForbidReflect = &b
		case "forbid_raw_pointers":
			b, ok := v.(bool)
			if !ok {
				return pr, fmt.Errorf("policies[%d].forbid_raw_pointers must be a bool", idx)
			}
			pr.ForbidRawPointers = &b
		case "forbid_unannotated_imports":
			b, ok := v.(bool)
			if !ok {
				return pr, fmt.Errorf("policies[%d].forbid_unannotated_imports must be a bool", idx)
			}
			pr.ForbidUnannotatedImports = &b
		case "doc":
			s, ok := v.(string)
			if !ok {
				return pr, fmt.Errorf("policies[%d].doc must be a string", idx)
			}
			pr.Doc = s
		default:
			return pr, fmt.Errorf("policies[%d]: unknown key %q", idx, k)
		}
	}
	return pr, nil
}

func validatePolicies(rules []PolicyRule) error {
	for i, pr := range rules {
		if len(pr.Paths) == 0 {
			return fmt.Errorf("policies[%d]: paths must not be empty", i)
		}
		if pr.Mode != "" && !pr.Mode.IsValid() {
			return fmt.Errorf("policies[%d]: invalid mode %q (expected \"standard\", \"strict\", or \"disabled\")", i, pr.Mode)
		}
	}
	return nil
}

func clonePolicyRule(pr PolicyRule) PolicyRule {
	cp := pr
	if pr.Paths != nil {
		cp.Paths = append([]string(nil), pr.Paths...)
	}
	if pr.StrictDrops != nil {
		v := *pr.StrictDrops
		cp.StrictDrops = &v
	}
	if pr.ForbidUnsafe != nil {
		v := *pr.ForbidUnsafe
		cp.ForbidUnsafe = &v
	}
	if pr.ForbidReflect != nil {
		v := *pr.ForbidReflect
		cp.ForbidReflect = &v
	}
	if pr.ForbidRawPointers != nil {
		v := *pr.ForbidRawPointers
		cp.ForbidRawPointers = &v
	}
	if pr.ForbidUnannotatedImports != nil {
		v := *pr.ForbidUnannotatedImports
		cp.ForbidUnannotatedImports = &v
	}
	return cp
}
