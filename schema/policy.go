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

// LintLevel mirrors Rust's four lint levels (allow < warn < deny < forbid).
// Once a matching rule sets LintForbid, later/narrower rules cannot downgrade
// it or add allowlist exemptions.
type LintLevel string

const (
	// LintAllow permits the construct silently.
	LintAllow LintLevel = "allow"
	// LintWarn emits a non-fatal warning diagnostic unless allowlisted.
	LintWarn LintLevel = "warn"
	// LintDeny emits an error diagnostic unless allowlisted or overridden by a
	// narrower rule.
	LintDeny LintLevel = "deny"
	// LintForbid emits an error diagnostic and cannot be weakened or allowlisted
	// by any subsequent rule.
	LintForbid LintLevel = "forbid"
)

// IsValid reports whether l is a recognized lint level.
func (l LintLevel) IsValid() bool {
	switch l {
	case LintAllow, LintWarn, LintDeny, LintForbid:
		return true
	default:
		return false
	}
}

// DiagnosticSeverity controls whether diagnostics for a matching package path
// are reported as CI-failing errors or non-fatal rollout warnings.
type DiagnosticSeverity string

const (
	// SeverityError reports diagnostics as errors (exit code 1).
	SeverityError DiagnosticSeverity = "error"
	// SeverityWarning downgrades diagnostics to warnings (exit code 0) for
	// incremental rollout on a package path before enabling CI enforcement.
	SeverityWarning DiagnosticSeverity = "warning"
)

// IsValid reports whether s is a recognized diagnostic severity.
func (s DiagnosticSeverity) IsValid() bool {
	switch s {
	case SeverityError, SeverityWarning:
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
	Severity                 DiagnosticSeverity
	StrictDrops              *bool
	ForbidUnsafe             *bool
	ForbidReflect            *bool
	ForbidRawPointers        *bool
	ForbidUnannotatedImports *bool
	AllowUnannotatedImports  []string
	InlineDirectives         LintLevel
	AllowInlineDirectives    []string
	ExpectInlineDirectives   []string
	Doc                      string
}

// EffectivePolicy is the resolved policy applied to a single Go package path.
type EffectivePolicy struct {
	Mode                     PolicyMode
	Severity                 DiagnosticSeverity
	StrictDrops              bool
	ForbidUnsafe             bool
	ForbidReflect            bool
	ForbidRawPointers        bool
	ForbidUnannotatedImports bool
	AllowUnannotatedImports  []string
	InlineDirectives         LintLevel
	AllowInlineDirectives    []string
	ExpectInlineDirectives   []string
}

// HasPackage reports whether pkgPath has any ownership entries registered in r.
func (r *Registry) HasPackage(pkgPath string) bool {
	if r == nil {
		return false
	}
	pkg, ok := r.packages[pkgPath]
	if !ok || pkg == nil {
		return false
	}
	return len(pkg.Types)+len(pkg.Functions)+len(pkg.Methods) > 0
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
// When a matching rule omits mode (Mode == ""), it patches only the fields
// explicitly set on that rule, preserving all other settings inherited from
// earlier rules. When a matching rule specifies mode explicitly, it starts
// from that mode's defaults and then applies any overrides set on the rule.
//
// InlineDirectives follows Rust's lint level hierarchy (allow < warn < deny <
// forbid): mode = "standard" defaults to "allow", mode = "strict" defaults to
// "deny", and once any matching rule sets "forbid", subsequent checked rules
// cannot downgrade it or grant allow/expect exemptions.
func (r *Registry) ResolvePolicy(pkgPath string, defaultStrictDrops bool) EffectivePolicy {
	eff := EffectivePolicy{
		Mode:             PolicyStandard,
		Severity:         SeverityError,
		StrictDrops:      defaultStrictDrops,
		InlineDirectives: LintAllow,
	}
	if r == nil {
		return eff
	}

	everForbidden := false
	for _, rule := range r.policies {
		if !ruleMatchesPath(rule.Paths, pkgPath) {
			continue
		}
		wasForbidden := everForbidden || eff.InlineDirectives == LintForbid
		switch rule.Mode {
		case "":
			if eff.Mode != PolicyDisabled {
				if rule.Severity != "" {
					eff.Severity = rule.Severity
				}
				applyBoolOverrides(&eff, rule)
				applyAllowUnannotatedImports(&eff, rule, false)
				applyInlineDirectiveOverrides(&eff, rule, false)
			}
		case PolicyDisabled:
			eff = EffectivePolicy{
				Mode:             PolicyDisabled,
				Severity:         SeverityError,
				InlineDirectives: LintAllow,
			}
		case PolicyStrict:
			eff = EffectivePolicy{
				Mode:                     PolicyStrict,
				Severity:                 SeverityError,
				StrictDrops:              true,
				ForbidUnsafe:             true,
				ForbidReflect:            false,
				ForbidRawPointers:        true,
				ForbidUnannotatedImports: true,
				InlineDirectives:         LintDeny,
			}
			if rule.Severity != "" {
				eff.Severity = rule.Severity
			}
			if wasForbidden {
				eff.InlineDirectives = LintForbid
			}
			applyBoolOverrides(&eff, rule)
			applyAllowUnannotatedImports(&eff, rule, true)
			applyInlineDirectiveOverrides(&eff, rule, true)
		case PolicyStandard:
			eff = EffectivePolicy{
				Mode:             PolicyStandard,
				Severity:         SeverityError,
				StrictDrops:      defaultStrictDrops,
				InlineDirectives: LintAllow,
			}
			if rule.Severity != "" {
				eff.Severity = rule.Severity
			}
			if wasForbidden {
				eff.InlineDirectives = LintForbid
			}
			applyBoolOverrides(&eff, rule)
			applyAllowUnannotatedImports(&eff, rule, true)
			applyInlineDirectiveOverrides(&eff, rule, true)
		}
		if eff.InlineDirectives == LintForbid {
			everForbidden = true
		}
	}
	return eff
}

func applyAllowUnannotatedImports(eff *EffectivePolicy, rule PolicyRule, resetLists bool) {
	if rule.AllowUnannotatedImports == nil {
		return
	}
	if resetLists || len(rule.AllowUnannotatedImports) == 0 {
		eff.AllowUnannotatedImports = appendUniqueStrings(nil, rule.AllowUnannotatedImports)
	} else {
		eff.AllowUnannotatedImports = appendUniqueStrings(eff.AllowUnannotatedImports, rule.AllowUnannotatedImports)
	}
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

func applyInlineDirectiveOverrides(eff *EffectivePolicy, rule PolicyRule, resetLists bool) {
	if eff.InlineDirectives == LintForbid {
		eff.AllowInlineDirectives = nil
		eff.ExpectInlineDirectives = nil
		return
	}
	if rule.InlineDirectives != "" {
		eff.InlineDirectives = rule.InlineDirectives
		if eff.InlineDirectives == LintForbid {
			eff.AllowInlineDirectives = nil
			eff.ExpectInlineDirectives = nil
			return
		}
	}
	if rule.AllowInlineDirectives != nil {
		if resetLists || len(rule.AllowInlineDirectives) == 0 {
			eff.AllowInlineDirectives = appendUniqueStrings(nil, rule.AllowInlineDirectives)
		} else {
			eff.AllowInlineDirectives = appendUniqueStrings(eff.AllowInlineDirectives, rule.AllowInlineDirectives)
		}
	}
	if rule.ExpectInlineDirectives != nil {
		if resetLists || len(rule.ExpectInlineDirectives) == 0 {
			eff.ExpectInlineDirectives = appendUniqueStrings(nil, rule.ExpectInlineDirectives)
		} else {
			eff.ExpectInlineDirectives = appendUniqueStrings(eff.ExpectInlineDirectives, rule.ExpectInlineDirectives)
		}
	}
}

func appendUniqueStrings(base, extra []string) []string {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(base)+len(extra))
	out := make([]string, 0, len(base)+len(extra))
	for _, s := range base {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, s := range extra {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// MatchInlineDirectivePattern reports whether an allow_inline_directives or
// expect_inline_directives entry matches a declaration symbol (or the special
// "lifetime" category when isLifetime is true). Pointer receiver prefixes
// ("(*T).M") are treated literally rather than as glob wildcards.
func MatchInlineDirectivePattern(pattern, symbol string, isLifetime bool) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == "lifetime" {
		return isLifetime
	}
	if pattern == symbol {
		return true
	}
	if strings.HasPrefix(pattern, "(*") {
		if !strings.HasPrefix(symbol, "(*") {
			return false
		}
		ok, err := path.Match(pattern[2:], symbol[2:])
		return err == nil && ok
	}
	ok, err := path.Match(pattern, symbol)
	return err == nil && ok
}

func validateInlineDirectivePattern(pattern string) error {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return fmt.Errorf("pattern must not be empty")
	}
	if p == "lifetime" {
		return nil
	}
	if strings.HasPrefix(p, "(*") {
		p = p[2:]
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("invalid pattern %q: %w", pattern, err)
	}
	return nil
}

func ruleMatchesPath(patterns []string, pkgPath string) bool {
	for _, pat := range patterns {
		if matchPolicyPath(pat, pkgPath) {
			return true
		}
	}
	return false
}

// MatchPolicyPath reports whether pkgPath matches a policy glob pattern
// supporting "**" (zero or more path segments) and path.Match syntax.
func MatchPolicyPath(pattern, pkgPath string) bool {
	return matchPolicyPath(pattern, pkgPath)
}

func validatePolicyPath(pattern string) error {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return fmt.Errorf("pattern must not be empty")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
		}
	}
	return nil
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
		case "severity":
			s, ok := v.(string)
			if !ok {
				return pr, fmt.Errorf("policies[%d].severity must be a string", idx)
			}
			pr.Severity = DiagnosticSeverity(s)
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
		case "allow_unannotated_imports":
			arr, ok := v.([]any)
			if !ok {
				return pr, fmt.Errorf("policies[%d].allow_unannotated_imports must be an array of strings", idx)
			}
			pr.AllowUnannotatedImports = make([]string, 0, len(arr))
			for j, item := range arr {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return pr, fmt.Errorf("policies[%d].allow_unannotated_imports[%d] must be a non-empty string", idx, j)
				}
				pr.AllowUnannotatedImports = append(pr.AllowUnannotatedImports, s)
			}
		case "inline_directives":
			s, ok := v.(string)
			if !ok {
				return pr, fmt.Errorf("policies[%d].inline_directives must be a string", idx)
			}
			pr.InlineDirectives = LintLevel(s)
		case "allow_inline_directives":
			arr, ok := v.([]any)
			if !ok {
				return pr, fmt.Errorf("policies[%d].allow_inline_directives must be an array of strings", idx)
			}
			pr.AllowInlineDirectives = make([]string, 0, len(arr))
			for j, item := range arr {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return pr, fmt.Errorf("policies[%d].allow_inline_directives[%d] must be a non-empty string", idx, j)
				}
				pr.AllowInlineDirectives = append(pr.AllowInlineDirectives, s)
			}
		case "expect_inline_directives":
			arr, ok := v.([]any)
			if !ok {
				return pr, fmt.Errorf("policies[%d].expect_inline_directives must be an array of strings", idx)
			}
			pr.ExpectInlineDirectives = make([]string, 0, len(arr))
			for j, item := range arr {
				s, ok := item.(string)
				if !ok || strings.TrimSpace(s) == "" {
					return pr, fmt.Errorf("policies[%d].expect_inline_directives[%d] must be a non-empty string", idx, j)
				}
				pr.ExpectInlineDirectives = append(pr.ExpectInlineDirectives, s)
			}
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
		for j, pat := range pr.Paths {
			if err := validatePolicyPath(pat); err != nil {
				return fmt.Errorf("policies[%d].paths[%d]: %w", i, j, err)
			}
		}
		if pr.Mode != "" && !pr.Mode.IsValid() {
			return fmt.Errorf("policies[%d]: invalid mode %q (expected \"standard\", \"strict\", or \"disabled\")", i, pr.Mode)
		}
		if pr.Severity != "" && !pr.Severity.IsValid() {
			return fmt.Errorf("policies[%d]: invalid severity %q (expected \"error\" or \"warning\")", i, pr.Severity)
		}
		for j, pat := range pr.AllowUnannotatedImports {
			if err := validatePolicyPath(pat); err != nil {
				return fmt.Errorf("policies[%d].allow_unannotated_imports[%d]: %w", i, j, err)
			}
		}
		if pr.InlineDirectives != "" && !pr.InlineDirectives.IsValid() {
			return fmt.Errorf("policies[%d]: invalid inline_directives %q (expected \"allow\", \"warn\", \"deny\", or \"forbid\")", i, pr.InlineDirectives)
		}
		if pr.InlineDirectives == LintForbid && (len(pr.AllowInlineDirectives) > 0 || len(pr.ExpectInlineDirectives) > 0) {
			return fmt.Errorf("policies[%d]: cannot combine inline_directives = \"forbid\" with allow_inline_directives or expect_inline_directives", i)
		}
		for j, pat := range pr.AllowInlineDirectives {
			if err := validateInlineDirectivePattern(pat); err != nil {
				return fmt.Errorf("policies[%d].allow_inline_directives[%d]: %w", i, j, err)
			}
		}
		for j, pat := range pr.ExpectInlineDirectives {
			if err := validateInlineDirectivePattern(pat); err != nil {
				return fmt.Errorf("policies[%d].expect_inline_directives[%d]: %w", i, j, err)
			}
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
	if pr.AllowUnannotatedImports != nil {
		cp.AllowUnannotatedImports = make([]string, len(pr.AllowUnannotatedImports))
		copy(cp.AllowUnannotatedImports, pr.AllowUnannotatedImports)
	}
	if pr.AllowInlineDirectives != nil {
		cp.AllowInlineDirectives = make([]string, len(pr.AllowInlineDirectives))
		copy(cp.AllowInlineDirectives, pr.AllowInlineDirectives)
	}
	if pr.ExpectInlineDirectives != nil {
		cp.ExpectInlineDirectives = make([]string, len(pr.ExpectInlineDirectives))
		copy(cp.ExpectInlineDirectives, pr.ExpectInlineDirectives)
	}
	return cp
}
