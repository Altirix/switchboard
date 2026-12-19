package runner

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Altirix/switchboard/internal/store"
)

// This file holds the commands that the runner may start, and the check of a spawn's command and env against them
// (docs/design.md, section 6.5). The gateway still sends the command with its templates filled in. The runner
// starts it only when it is one of the kind's commands in its own config, with each template filled in with a value
// that the runner checks itself. So a gateway that is taken over cannot run another program, or another argument
// or env, as the units' users.

// Command is a program and its environment, as in the gateway's config. The arguments and the env values may hold
// templates, such as {workspace}.
type Command struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
}

// Endpoint is an endpoint of a kind with a server of its own.
type Endpoint struct {
	Server Command `json:"server"`
}

// check refuses a command that does not start with an absolute path.
func (c *Command) check(what string) error {
	if len(c.Command) == 0 || !filepath.IsAbs(c.Command[0]) {
		return fmt.Errorf("%s.command must start with an absolute path", what)
	}
	return nil
}

// checkCommands checks each command of a kind.
func (k Kind) checkCommands() error {
	problems := []error{k.Server.check("server")}
	for _, name := range slices.Sorted(maps.Keys(k.Endpoints)) {
		e := k.Endpoints[name]
		problems = append(problems, nameOK("endpoint", name), e.Server.check("endpoints."+name+".server"))
	}
	for _, name := range slices.Sorted(maps.Keys(k.Sidecars)) {
		c := k.Sidecars[name]
		problems = append(problems, nameOK("sidecar", name), c.check("sidecars."+name))
	}
	if k.Cache != nil {
		problems = append(problems, k.Cache.check("cache"))
	}
	if k.View != nil {
		problems = append(problems, k.View.check("view"))
	}
	return errors.Join(problems...)
}

func nameOK(what, name string) error {
	if !sidecarRE.MatchString(name) {
		return fmt.Errorf("%s %q: use 1 to 32 of a-z, 0-9 and -", what, name)
	}
	return nil
}

// value is what a template may be filled in with: one exact value, a clean path in a folder, or a value that a
// pattern matches.
type value struct {
	exact   string
	inside  string
	pattern string
	check   func(string) bool
}

func exact(v string) value  { return value{exact: v} }
func inside(d string) value { return value{inside: d} }

// templates are the values of each template of a set of commands, by the template, such as "{session}".
type templates map[string]value

// template is a command of the config, with the values that its templates take.
type template struct {
	Command
	values templates
	// literalPath is true when the gateway sends the program's path as it is in the config: it fills in the
	// templates of a server's and a sidecar's arguments only. A builder's path takes them too.
	literalPath bool
}

// hexRE and commitRE are the values of {sha256} and {commit}.
const (
	hexRE    = `[0-9a-f]{64}`
	commitRE = `[0-9a-f]{40}(?:[0-9a-f]{24})?`
)

// commands gives the commands of the kind that a spawn may run, with the values of their templates. dir is the
// unit's folder, and sockets the folder of the session's sidecar sockets.
func (s *Server) commands(r *Request, k *Kind, dir, sockets string) []template {
	project := filepath.Join(s.cfg.StateDir, "projects", r.Project)
	if r.Build {
		var out []template
		if k.Cache != nil {
			out = append(out, template{Command: *k.Cache, values: templates{
				"{sample}": inside(filepath.Join(project, "samples")), "{out}": inside(dir),
				"{name}": {check: store.ValidName}, "{sha256}": {pattern: hexRE},
			}})
		}
		if k.View != nil {
			out = append(out, template{Command: *k.View, values: templates{
				"{src}": inside(dir), "{out}": inside(dir), "{commit}": {pattern: commitRE},
			}})
		}
		return out
	}
	session, name := r.Session, r.Project
	if r.Probe {
		session, name = "probe", r.Kind
	}
	values := templates{"{session}": exact(session), "{project}": exact(name), "{workspace}": inside(dir), "{home}": inside(dir)}
	for sc := range k.Sidecars {
		values["{sidecar."+sc+".socket}"] = exact(filepath.Join(sockets, sc+".sock"))
	}
	if r.Sidecar != "" {
		c, ok := k.Sidecars[r.Sidecar]
		if !ok {
			return nil
		}
		return []template{{Command: c, values: values, literalPath: true}}
	}
	// The project's own endpoint and each other endpoint run one of these, as the same user in the same folders.
	out := []template{{Command: k.Server, values: values, literalPath: true}}
	for _, e := range slices.Sorted(maps.Keys(k.Endpoints)) {
		out = append(out, template{Command: k.Endpoints[e].Server, values: values, literalPath: true})
	}
	return out
}

// switchboardEnv are the variables that the gateway gives each server and sidecar, as templates. builtinEnv adds
// the values of the templates that only they take.
var switchboardEnv = map[string]string{
	"SWITCHBOARD_SESSION": "{session}", "SWITCHBOARD_PROJECT": "{project}", "SWITCHBOARD_CLIENT": "{client}",
	"SWITCHBOARD_WORKDIR": "{workspace}", "SWITCHBOARD_HOME": "{home}", "SWITCHBOARD_SAMPLES": "{samples}",
	"SWITCHBOARD_ENDPOINT": "{endpoint}", "SWITCHBOARD_PROBE": "1",
}

// maxClient is the longest client name in SWITCHBOARD_CLIENT. The gateway sends at most 64 bytes.
const maxClient = 256

// builtinEnv gives the SWITCHBOARD_ variables that a spawn may set, with the values of their templates.
func (s *Server) builtinEnv(r *Request, t *template, k *Kind) (map[string]string, templates) {
	env := maps.Clone(switchboardEnv)
	values := maps.Clone(t.values)
	values["{samples}"] = exact(filepath.Join(s.cfg.StateDir, "projects", r.Project, "samples"))
	values["{endpoint}"] = value{pattern: shortName}
	values["{client}"] = value{check: func(v string) bool {
		return len(v) <= maxClient && !strings.ContainsFunc(v, unicode.IsControl)
	}}
	for sc := range k.Sidecars {
		env["SWITCHBOARD_SIDECAR_"+strings.ToUpper(strings.ReplaceAll(sc, "-", "_"))] = "{sidecar." + sc + ".socket}"
	}
	return env, values
}

// allowCommand refuses a spawn whose command is not one of the kind's commands in the runner's config, or whose env
// sets a variable that the command's config does not name. Each template must be filled in with a value that the
// runner checks: a path in the unit's folder, the session's own id and project, or the socket of a sidecar. The
// error names the program and the variable, but no value: an env value of the config may be a secret.
func (s *Server) allowCommand(r *Request, k *Kind, dir, sockets string) error {
	err := fmt.Errorf("command %s is not one of kind %s's commands in the runner's config, with values that it allows", r.Command[0], r.Kind)
	for _, t := range s.commands(r, k, dir, sockets) {
		if !t.matches(r.Command) {
			continue
		}
		key, ok := s.envAllowed(r, &t, k)
		if ok {
			return nil
		}
		if strings.HasPrefix(err.Error(), "command ") {
			err = fmt.Errorf("env %s is not in the runner's config of kind %s, or its value is not one that it allows", key, r.Kind)
		}
	}
	return err
}

// envAllowed reports whether each variable of the spawn's env is one that the template or the gateway sets, with a
// value that the runner allows. When one is not, it gives its name.
func (s *Server) envAllowed(r *Request, t *template, k *Kind) (string, bool) {
	var builtin map[string]string
	var builtinValues templates
	if !r.Build {
		builtin, builtinValues = s.builtinEnv(r, t, k)
	}
	for _, kv := range r.Env {
		key, v, _ := strings.Cut(kv, "=")
		own, isOwn := t.Env[key]
		b, isBuiltin := builtin[key]
		ownOK := isOwn && t.values.match(own, v)
		if builtinOK := isBuiltin && builtinValues.match(b, v); !ownOK && !builtinOK {
			return key, false
		}
	}
	return "", true
}

// matches reports whether argv is the template's command with its templates filled in.
func (t *template) matches(argv []string) bool {
	if len(argv) != len(t.Command.Command) {
		return false
	}
	for i, a := range t.Command.Command {
		if i == 0 && t.literalPath {
			if argv[0] != a {
				return false
			}
			continue
		}
		if !t.values.match(a, argv[i]) {
			return false
		}
	}
	return true
}

// templateRE finds a template in an argument.
var templateRE = regexp.MustCompile(`\{[a-z0-9._-]+\}`)

// match reports whether v is the argument a with each of its templates filled in with a value that the template
// takes. A text in braces that is not a template of the set is plain text, as the gateway leaves it.
func (ts templates) match(a, v string) bool {
	var re strings.Builder
	var checks []value
	re.WriteString("^")
	last := 0
	for _, loc := range templateRE.FindAllStringIndex(a, -1) {
		re.WriteString(regexp.QuoteMeta(a[last:loc[0]]))
		last = loc[1]
		tv, ok := ts[a[loc[0]:loc[1]]]
		switch {
		case !ok:
			re.WriteString(regexp.QuoteMeta(a[loc[0]:loc[1]]))
		case tv.inside != "" || tv.check != nil:
			re.WriteString(`(?s:(.*))`)
			checks = append(checks, tv)
		case tv.pattern != "":
			re.WriteString("(?:" + tv.pattern + ")")
		default:
			re.WriteString(regexp.QuoteMeta(tv.exact))
		}
	}
	re.WriteString(regexp.QuoteMeta(a[last:]) + "$")
	m := regexp.MustCompile(re.String()).FindStringSubmatch(v)
	if m == nil {
		return false
	}
	for i, tv := range checks {
		got := m[i+1]
		if tv.check != nil && !tv.check(got) || tv.inside != "" && !clean(got) {
			return false
		}
		if tv.inside != "" && got != tv.inside && !strings.HasPrefix(got, tv.inside+"/") {
			return false
		}
	}
	return true
}
