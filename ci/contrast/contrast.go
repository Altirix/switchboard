// Package contrast checks the colours of the portal's style sheets (docs/portal.md, sections 8 and 9). Each token has
// a light and a dark value, and each text is at least 4.5:1 on what is behind it, in each theme.
//
// axe checks the pages that the demo shows, as they stand. This check reads the sheets, so it also covers what axe
// does not see there: a row under the pointer, a page that lost its connection, a state that the demo does not have.
package contrast

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// minimum is the contrast of text of WCAG 2.2 AA. Large text may have less there, and not here.
const minimum = 4.5

// Config says what the sheets cannot: which grounds hold text, and which text. A selector is the whole selector list
// of a rule. One that no rule has is a problem, so the lists stay true.
type Config struct {
	// Grounds are the tokens that text with no ground of its own can stand on.
	Grounds []string
	// Inherit are the text tokens that a ground must hold when its rule sets no text colour.
	Inherit []string
	// Extra are more text tokens that show on the ground of a rule, because another rule sets them.
	Extra map[string][]string
	// NoText are the rules that colour something with no text in it. A meter, a progress bar and a pseudo-element
	// with no text colour need no entry.
	NoText []string
	// Disabled are the rules that fade a control that is off. WCAG asks no contrast of it.
	Disabled []string
	// Faded are the rules that fade things on --equip, with the start of the selectors of those things.
	Faded map[string]string
}

// Portal is the Config of the portal's sheets.
var Portal = Config{
	Grounds: []string{"bg", "surface", "hover"},
	Inherit: []string{"text", "muted", "accent"},
	Extra: map[string][]string{
		".btn:hover":        {"muted", "accent"}, // .btn.icon and .btn.quiet
		".chip:hover":       {"accent"},          // the chosen chip
		".btn.danger:hover": {"danger"},
	},
	NoText: []string{
		".shell", ".jack.active", ".display", ".render-stack", `.swatch[class*=" s"]`, ".chart .hover:hover",
	},
	Disabled: []string{"input:disabled"},
	Faded:    map[string]string{".bay.lost .jacks": ".jack."},
}

// view is one set of token values that a page can have.
type view struct {
	name   string
	tokens theme
	// equip is true inside the nav rail and the board, which are dark in both themes.
	equip bool
}

// checker gathers the problems. Several views can have the same one, so it is a set in the order found.
type checker struct {
	Config
	problems []string
}

func (c *checker) report(format string, args ...any) {
	if p := fmt.Sprintf(format, args...); !slices.Contains(c.problems, p) {
		c.problems = append(c.problems, p)
	}
}

// Check reads theme.css and portal.css from static and returns each problem found.
func Check(static fs.FS, cfg Config) ([]string, error) {
	sheets := map[string][]rule{}
	for _, name := range []string{"theme.css", "portal.css"} {
		data, err := fs.ReadFile(static, name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if sheets[name], err = parse(string(data)); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	c := &checker{Config: cfg}
	views := c.views(sheets["theme.css"])
	rules := sheets["portal.css"]
	c.selectors(rules)
	for _, v := range slices.Concat(views, changedViews(views, rules)) {
		for _, r := range rules {
			c.rule(v, r)
		}
	}
	for _, v := range views {
		c.fades(v, rules)
	}
	return c.problems, nil
}

// views reads the themes, and reports each token that one of them lacks.
func (c *checker) views(rules []rule) []view {
	light, dark, system, equip := theme{}, theme{}, theme{}, theme{}
	for _, r := range rules {
		for _, d := range r.decls {
			name, ok := strings.CutPrefix(d.prop, "--")
			if !ok {
				continue
			}
			for _, at := range []struct {
				selector string
				tokens   theme
				media    bool
			}{
				{":root", light, false},
				{".t-dark", dark, false},
				{".equip", equip, false},
				{":root:not(.t-light)", system, true},
			} {
				if r.has(at.selector) && at.media == (r.media != "") {
					at.tokens[name] = d.value
				}
			}
		}
	}
	all := maps.Clone(light)
	maps.Copy(all, dark)
	maps.Copy(all, system)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		switch {
		case light[name] == "":
			c.report("theme.css: --%s has no light value in :root", name)
		case dark[name] == "":
			c.report("theme.css: --%s has no dark value in .t-dark", name)
		case system[name] == "":
			c.report("theme.css: --%s has no dark value for the system setting", name)
		case dark[name] != system[name]:
			c.report("theme.css: --%s is %s in .t-dark and %s for the system setting", name, dark[name], system[name])
		}
	}
	return []view{
		{name: "light", tokens: light},
		{name: "dark", tokens: light.with(system)},
		{name: "light, on the rail or the board", tokens: light.with(equip), equip: true},
		{name: "dark, on the rail or the board", tokens: light.with(system).with(equip), equip: true},
	}
}

// changedViews are the views again under each rule that gives a token another value, such as .stale main.
func changedViews(views []view, rules []rule) []view {
	var out []view
	for _, r := range rules {
		for _, v := range views {
			changes := theme{}
			for _, d := range r.decls {
				if name, ok := strings.CutPrefix(d.prop, "--"); ok && v.tokens[name] != "" {
					changes[name] = d.value
				}
			}
			if len(changes) > 0 {
				out = append(out, view{name: v.name + ", under " + r.selector, tokens: v.tokens.with(changes), equip: v.equip})
			}
		}
	}
	return out
}

// selectors reports each selector of the Config that no rule has.
func (c *checker) selectors(rules []rule) {
	named := slices.Concat(c.NoText, c.Disabled, slices.Collect(maps.Keys(c.Extra)), slices.Collect(maps.Keys(c.Faded)))
	slices.Sort(named)
	for _, s := range named {
		if !slices.ContainsFunc(rules, func(r rule) bool { return r.selector == s }) {
			c.report("ci/contrast names the rule %s, which portal.css does not have", s)
		}
	}
}

// texts returns the text colour of a rule and its ground, each "" when the rule sets none.
func texts(r rule) (text, ground string) {
	text, ground = r.get("color", "fill"), r.get("background", "background-color")
	if text == "inherit" || text == "currentColor" || text == "none" || text == "transparent" {
		text = ""
	}
	if ground == "none" || ground == "transparent" {
		ground = ""
	}
	return text, ground
}

// rule checks the text of one rule on its ground. Text with no ground of its own must do on every ground of a page.
func (c *checker) rule(v view, r rule) {
	text, ground := texts(r)
	if slices.Contains(c.NoText, r.selector) || text == "" && ground == "" {
		return
	}
	// --equip is a ground only where its own tokens hold.
	if (ground == "var(--equip)" || text == "var(--equip)") && !v.equip {
		return
	}
	if text != "" && !tokenRef.MatchString(text) {
		c.report("portal.css: %s: the text colour %s is not a token of theme.css", r.selector, text)
		return
	}
	var on []string
	if text != "" {
		on = append(on, text)
	} else if !graphic(r.selector) {
		on = refs(c.Inherit)
	}
	on = append(on, refs(c.Extra[r.selector])...)

	behind := refs(c.Grounds)
	if v.equip {
		behind = append(behind, "var(--equip)")
	}
	for _, t := range on {
		for _, b := range behind {
			c.pair(v, r, t, ground, b)
		}
	}
}

// pair checks a text on a ground, where behind shows through a ground that is a tint. With no ground, the text is on
// behind itself.
func (c *checker) pair(v view, r rule, text, ground, behind string) {
	where := ground
	if tint.MatchString(ground) {
		where += " over " + behind
	}
	if ground == "" {
		ground, where = behind, behind
	}
	t, errText := v.tokens.colour(text)
	g, errGround := v.tokens.colour(ground)
	b, errBehind := v.tokens.colour(behind)
	for _, err := range []error{errText, errGround, errBehind} {
		if err != nil {
			c.report("portal.css: %s: %v", r.selector, err)
			return
		}
	}
	g = g.over(b)
	c.enough(v, r.selector, text+" on "+where, ratio(t.over(g), g))
}

func (c *checker) enough(v view, selector, what string, got float64) {
	if got < minimum {
		c.report("portal.css: %s: %s is %.2f:1 (%s), want %.1f:1", selector, what, got, v.name, minimum)
	}
}

// fades checks each rule that makes things see-through: the text and its ground both lose contrast.
func (c *checker) fades(v view, rules []rule) {
	for _, r := range rules {
		value := r.get("opacity")
		if value == "" || slices.Contains(c.Disabled, r.selector) {
			continue
		}
		opacity, err := strconv.ParseFloat(value, 64)
		if err != nil {
			c.report("portal.css: %s: cannot read the opacity %q", r.selector, value)
			continue
		}
		if opacity >= 1 {
			continue
		}
		prefix, ok := c.Faded[r.selector]
		if !ok {
			c.report("portal.css: %s: opacity %s fades text: use a token, such as --muted", r.selector, value)
			continue
		}
		if v.equip {
			c.faded(v, r.selector, opacity, prefix, rules)
		}
	}
}

// faded checks the rules that start with prefix, as they show on --equip with an opacity.
func (c *checker) faded(v view, selector string, opacity float64, prefix string, rules []rule) {
	back, err := v.tokens.colour("var(--equip)")
	if err != nil {
		c.report("portal.css: %s: %v", selector, err)
		return
	}
	for _, r := range rules {
		text, ground := texts(r)
		if text == "" || ground == "" || !strings.HasPrefix(r.selector, prefix) {
			continue
		}
		t, errText := v.tokens.colour(text)
		g, errGround := v.tokens.colour(ground)
		if errText != nil || errGround != nil {
			continue // rule has reported it
		}
		t.a, g.a = opacity, opacity
		what := fmt.Sprintf("%s on %s of %s at opacity %g", text, ground, r.selector, opacity)
		c.enough(v, selector, what, ratio(t.over(back), g.over(back)))
	}
}

// graphic reports whether each selector of a list is a part with no text: a meter, a progress bar or a pseudo-element.
func graphic(selector string) bool {
	for s := range strings.SplitSeq(selector, ",") {
		s = strings.TrimSpace(s)
		if !strings.Contains(s, "::") && !strings.HasPrefix(s, "meter") && !strings.HasPrefix(s, "progress") {
			return false
		}
	}
	return true
}

func refs(tokens []string) []string {
	out := make([]string, len(tokens))
	for i, t := range tokens {
		out[i] = "var(--" + t + ")"
	}
	return out
}
