package contrast

import (
	"fmt"
	"regexp"
	"strings"
)

// rule is one style rule: its selector list, the condition of the @media around it, and its declarations in order.
type rule struct {
	selector string
	media    string
	decls    []decl
}

type decl struct{ prop, value string }

var (
	comment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	spaces  = regexp.MustCompile(`\s+`)
)

// parse reads the rules of a style sheet. It knows what the portal's sheets use: rules, and rules in @media blocks.
func parse(css string) ([]rule, error) {
	css = comment.ReplaceAllString(css, "")
	var rules []rule
	media := ""
	for {
		css = strings.TrimSpace(css)
		if css == "" {
			if media != "" {
				return nil, fmt.Errorf("%s has no end", media)
			}
			return rules, nil
		}
		if rest, ok := strings.CutPrefix(css, "}"); ok && media != "" {
			media, css = "", rest
			continue
		}
		head, rest, ok := strings.Cut(css, "{")
		head = spaces.ReplaceAllString(strings.TrimSpace(head), " ")
		if !ok || strings.ContainsAny(head, "};") {
			return nil, fmt.Errorf("no rule at %q", head)
		}
		if strings.HasPrefix(head, "@media") && media == "" {
			media, css = head, rest
			continue
		}
		body, after, ok := strings.Cut(rest, "}")
		if !ok || strings.Contains(body, "{") || strings.HasPrefix(head, "@") {
			return nil, fmt.Errorf("cannot read the rule %q", head)
		}
		rules = append(rules, rule{selector: head, media: media, decls: declarations(body)})
		css = after
	}
}

func declarations(body string) []decl {
	var decls []decl
	for part := range strings.SplitSeq(body, ";") {
		if prop, value, ok := strings.Cut(part, ":"); ok {
			value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "!important"))
			decls = append(decls, decl{prop: strings.TrimSpace(prop), value: spaces.ReplaceAllString(value, " ")})
		}
	}
	return decls
}

// get returns the last value of the first of props that the rule sets, or "".
func (r rule) get(props ...string) string {
	for _, prop := range props {
		for i := len(r.decls) - 1; i >= 0; i-- {
			if r.decls[i].prop == prop {
				return r.decls[i].value
			}
		}
	}
	return ""
}

// has reports whether selector is one of the rule's selector list.
func (r rule) has(selector string) bool {
	for s := range strings.SplitSeq(r.selector, ",") {
		if strings.TrimSpace(s) == selector {
			return true
		}
	}
	return false
}
