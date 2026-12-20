// Package names holds the validator of the names of kinds and projects (docs/developer-guide.md, section 14: one
// validator for each kind of input).
package names

import "regexp"

var rule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Valid reports whether s may name a kind or a project: 1 to 63 of a-z, 0-9 and -, not starting with -.
func Valid(s string) bool { return rule.MatchString(s) }
