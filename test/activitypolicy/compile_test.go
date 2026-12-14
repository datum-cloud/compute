// SPDX-License-Identifier: AGPL-3.0-only

package activitypolicy_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
)

// TestEveryRuleCompiles applies the checks the Activity service makes when a
// policy is written: a match is a boolean, each summary expression is a
// string, every summary closes its expressions, and names are unique. A
// summary expression may not contain "}}", where the template would end it.
func TestEveryRuleCompiles(t *testing.T) {
	for _, file := range policyFiles(t) {
		p := loadPolicy(t, filepath.Join(policyDir, file))
		seen := map[string]bool{}
		check := func(env *cel.Env, r rule) {
			if seen[r.Name] {
				t.Errorf("%s: rule name %s is used twice", file, r.Name)
			}
			seen[r.Name] = true

			ast, iss := env.Compile(r.Match)
			if iss.Err() != nil {
				t.Errorf("%s: rule %s: match: %v", file, r.Name, iss.Err())
			} else if !ast.OutputType().IsExactType(cel.BoolType) {
				t.Errorf("%s: rule %s: match returns %v, want bool", file, r.Name, ast.OutputType())
			}

			if strings.Count(r.Summary, "{{") != strings.Count(r.Summary, "}}") {
				t.Errorf("%s: rule %s: summary has unbalanced delimiters", file, r.Name)
			}
			for _, m := range summaryExpr.FindAllStringSubmatch(r.Summary, -1) {
				ast, iss := env.Compile(m[1])
				if iss.Err() != nil {
					t.Errorf("%s: rule %s: summary %q: %v", file, r.Name, m[0], iss.Err())
					continue
				}
				if out := ast.OutputType(); !out.IsExactType(cel.StringType) && !out.IsExactType(cel.DynType) {
					t.Errorf("%s: rule %s: summary %q returns %v, want string", file, r.Name, m[0], out)
				}
			}
		}
		for _, r := range p.Spec.AuditRules {
			check(auditEnv(t), r)
		}
		for _, r := range p.Spec.EventRules {
			check(eventEnv(t, nil), r)
		}
	}
}
