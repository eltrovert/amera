// Package area labels a project as work or personal.
package area

import (
	"path"
	"strings"
)

// Of returns "work" when a rule matches owner or project, "personal" when none does, and
// "unknown" when both are empty. A rule is a git owner or a project glob such as shop-api*.
func Of(owner, project string, rules []string) string {
	if owner == "" && project == "" {
		return "unknown"
	}
	for _, rule := range rules {
		rule = strings.ToLower(strings.TrimSpace(rule))
		if rule == "" {
			continue
		}
		for _, name := range []string{owner, project} {
			// A malformed glob matches nothing.
			if ok, _ := path.Match(rule, strings.ToLower(name)); ok && name != "" {
				return "work"
			}
		}
	}
	return "personal"
}
