package contrast

import (
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

const themeSheet = `/* tokens { } */
:root { --page: #FFFFFF; --ink: #000000; --grey: #767676; --pale: #999999; --equip: #111111; color-scheme: light; }
.t-dark, .equip { --page: #000000; --ink: #FFFFFF; --grey: #999999; --pale: #767676; }
.t-dark { --equip: #111111; }
@media (prefers-color-scheme: dark) {
  :root:not(.t-light) { --page: #000000; --ink: #FFFFFF; --grey: #999999; --pale: #767676; --equip: #111111; }
}`

var small = Config{Grounds: []string{"page"}, Inherit: []string{"ink"}}

func check(t *testing.T, theme, portal string, cfg Config) []string {
	t.Helper()
	problems, err := Check(fstest.MapFS{"theme.css": {Data: []byte(theme)}, "portal.css": {Data: []byte(portal)}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return problems
}

// The sheets of the portal itself pass, so a colour that breaks a rule fails the tests too.
func TestThePortalPasses(t *testing.T) {
	t.Parallel()
	problems, err := Check(os.DirFS("../../internal/portal/static"), Portal)
	if err != nil || len(problems) > 0 {
		t.Errorf("Check = %v, %v, want no problem", problems, err)
	}
}

func TestRatio(t *testing.T) {
	t.Parallel()
	values := theme{"white": "#FFFFFF", "black": "#000000", "grey": "#767676"}
	for _, tt := range []struct {
		a, b string
		want float64
	}{
		{"var(--white)", "var(--black)", 21},
		{"var(--black)", "var(--white)", 21},
		{"var(--white)", "var(--white)", 1},
		{"var(--grey)", "var(--white)", 4.54},
	} {
		a, errA := values.colour(tt.a)
		b, errB := values.colour(tt.b)
		if got := ratio(a, b); errA != nil || errB != nil || math.Abs(got-tt.want) > 0.005 {
			t.Errorf("ratio(%s, %s) = %.3f, want %.2f", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestEachTokenHasALightAndADarkValue(t *testing.T) {
	t.Parallel()
	system := "--equip: #111111; }\n}"
	for name, tt := range map[string]struct{ old, new, want string }{
		"no dark value":     {"color-scheme: light;", "--new: #FFFFFF;", "--new has no dark value in .t-dark"},
		"no light value":    {".t-dark { ", ".t-dark { --late: #111111; ", "--late has no light value"},
		"only by the class": {system, "}\n}", "--equip has no dark value for the system setting"},
		"two dark values":   {system, "--equip: #121212; }\n}", "--equip is #111111 in .t-dark and #121212 for the system setting"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			problems := check(t, strings.Replace(themeSheet, tt.old, tt.new, 1), "", small)

			if len(problems) != 1 || !strings.Contains(problems[0], tt.want) {
				t.Errorf("problems = %q, want one with %q", problems, tt.want)
			}
		})
	}
}

func TestTextIsReadableOnItsGround(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		portal string
		cfg    Config
		want   []string
	}{
		"text on the page":     {portal: ".a { color: var(--grey); }"},
		"text that is pale":    {portal: ".a { color: var(--pale); }", want: []string{".a: var(--pale) on var(--page) is 2.85:1 (light)"}},
		"text of a chart":      {portal: ".a { fill: var(--pale); }", want: []string{".a: var(--pale) on var(--page) is 2.85:1 (light)"}},
		"the last value wins":  {portal: ".a { color: var(--pale); color: var(--ink) !important; }"},
		"text of the parent":   {portal: ".a { color: inherit; background: none; }"},
		"its own ground":       {portal: ".a { color: var(--page); background: var(--ink); }"},
		"inherited text":       {portal: ".a { background: var(--ink); }", want: []string{".a: var(--ink) on var(--ink) is 1.00:1 (light)"}},
		"a graphic":            {portal: ".a::before, meter, progress { background: var(--ink); }"},
		"text beside graphics": {portal: ".a::before, .b { background: var(--ink); }", want: []string{"var(--ink) on var(--ink)"}},
		"a rule with no text":  {portal: ".a { background: var(--ink); }", cfg: Config{NoText: []string{".a"}}},
		"extra text": {
			portal: ".a { background: var(--page); }", cfg: Config{Extra: map[string][]string{".a": {"pale"}}},
			want: []string{".a: var(--pale) on var(--page) is 2.85:1 (light)"},
		},
		"a tint": {
			portal: ".a:hover { color: var(--grey); background: color-mix(in srgb, var(--ink) 10%, transparent); }",
			want:   []string{"var(--grey) on color-mix(in srgb, var(--ink) 10%, transparent) over var(--page) is 3.6"},
		},
		"on a phone":        {portal: "@media (max-width: 9px) { .a { color: var(--pale); } }", want: []string{".a: var(--pale)"}},
		"the rail is dark":  {portal: ".a { color: var(--ink); background: var(--equip); }"},
		"a mark on a light": {portal: ".a { color: var(--equip); background: var(--ink); }"},
		"a colour by hand":  {portal: ".a { color: #000; }", want: []string{"the text colour #000 is not a token"}},
		"an unknown token":  {portal: ".a { color: var(--none); }", want: []string{".a: --none has no colour"}},
		"an unknown ground": {portal: ".a { color: var(--ink); background: url(x.png); }", want: []string{`cannot read the colour "url(x.png)"`}},
		"a token of a token": {
			portal: ".a { color: var(--ink); }\n.old { --ink: var(--pale); }",
			want:   []string{".a: var(--ink) on var(--page) is 2.85:1 (light, under .old)"},
		},
		"a stale entry": {cfg: Config{NoText: []string{".gone"}}, want: []string{"names the rule .gone"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			cfg.Grounds, cfg.Inherit = small.Grounds, small.Inherit

			problems := check(t, themeSheet, tt.portal, cfg)

			if (len(problems) == 0) != (len(tt.want) == 0) {
				t.Fatalf("problems = %q, want %q", problems, tt.want)
			}
			for _, want := range tt.want {
				if !strings.Contains(strings.Join(problems, "\n"), want) {
					t.Errorf("problems = %q, want one with %q", problems, want)
				}
			}
		})
	}
}

func TestAnOpacityMayNotFadeText(t *testing.T) {
	t.Parallel()
	const jack = ".jack.up { color: var(--equip); background: var(--ink); }\n.jack.free { background: var(--page); }\n"
	faded := Config{Faded: map[string]string{".lost": ".jack."}}
	for name, tt := range map[string]struct {
		portal string
		cfg    Config
		want   string
	}{
		"not listed":        {portal: ".a { opacity: 0.9; }", want: ".a: opacity 0.9 fades text"},
		"not see-through":   {portal: ".a { opacity: 1; }"},
		"not a number":      {portal: ".a { opacity: half; }", want: `cannot read the opacity "half"`},
		"a disabled field":  {portal: ".a { opacity: 0.5; }", cfg: Config{Disabled: []string{".a"}}},
		"a mark that shows": {portal: jack + ".lost { opacity: 0.8; }", cfg: faded},
		"a mark too faint":  {portal: jack + ".lost { opacity: 0.4; }", cfg: faded, want: ".lost: var(--equip) on var(--ink) of .jack.up at opacity 0.4"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := tt.cfg
			cfg.Grounds, cfg.Inherit = small.Grounds, small.Inherit

			problems := strings.Join(check(t, themeSheet, tt.portal, cfg), "\n")

			if (problems == "") != (tt.want == "") || !strings.Contains(problems, tt.want) {
				t.Errorf("problems = %q, want %q", problems, tt.want)
			}
		})
	}
}

func TestParse(t *testing.T) {
	t.Parallel()
	rules, err := parse("/* { */ a,\n b { color : red ; x }\n@media (x) { c { --y: 1 !important; } }\nd {}")
	want := []rule{
		{selector: "a, b", decls: []decl{{"color", "red"}}},
		{selector: "c", media: "@media (x)", decls: []decl{{"--y", "1"}}},
		{selector: "d"},
	}
	if err != nil || !reflect.DeepEqual(rules, want) {
		t.Errorf("parse = %+v, %v, want %+v", rules, err, want)
	}
}

func TestASheetThatCannotBeReadIsAnError(t *testing.T) {
	t.Parallel()
	for _, css := range []string{"a", "}", "a { color: red", "a { b { } }", "@layer x { a { } }", "@media (x) { a { }", "a; b { }"} {
		if rules, err := parse(css); err == nil {
			t.Errorf("parse(%q) = %+v, want an error", css, rules)
		}
	}
	for _, sheets := range []fstest.MapFS{{}, {"theme.css": {}}, {"theme.css": {Data: []byte("a")}, "portal.css": {}}} {
		if _, err := Check(sheets, small); err == nil {
			t.Errorf("Check of %v passed", sheets)
		}
	}
}
