package runner

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/store"
)

// This file holds the commands that the runner may start (docs/design.md, section 6.5). A spawn names the command:
// the kind's server, an endpoint, a sidecar or a builder. The runner takes the command from its own config and fills
// in each template with a value that it makes or checks itself. So a gateway that is taken over cannot run another
// program, or another argument or env, as the units' users.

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

// Values are the values of the templates of a command, by the template, such as "{session}".
type Values map[string]string

// Expand gives a command's path, arguments and environment, with the templates of values filled in. The path is
// taken as it is. base comes first, then the command's own env. The environment is sorted, so its order does not
// change.
func Expand(command []string, env map[string]string, values Values, base map[string]string) (argv, environ []string) {
	pairs := make([]string, 0, 2*len(values))
	for _, k := range slices.Sorted(maps.Keys(values)) {
		pairs = append(pairs, k, values[k])
	}
	r := strings.NewReplacer(pairs...)
	vars := maps.Clone(base)
	if vars == nil {
		vars = map[string]string{}
	}
	for k, v := range env {
		vars[k] = r.Replace(v)
	}
	argv = make([]string, 0, len(command))
	argv = append(argv, command[0])
	for _, a := range command[1:] {
		argv = append(argv, r.Replace(a))
	}
	environ = make([]string, 0, len(vars))
	for k, v := range vars {
		environ = append(environ, k+"="+v)
	}
	slices.Sort(environ)
	return argv, environ
}

// SidecarVar is the variable that holds the socket of a sidecar, such as SWITCHBOARD_SIDECAR_MY_ENGINE for the
// sidecar my-engine.
func SidecarVar(name string) string {
	return "SWITCHBOARD_SIDECAR_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// Builders that a build may name.
const (
	BuilderCache = "cache"
	BuilderView  = "view"
)

// Build vars: the values that a build sends for the templates of its builder.
const (
	VarSample = "sample"
	VarName   = "name"
	VarSHA256 = "sha256"
	VarCommit = "commit"
)

var (
	hexRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitRE = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
)

// maxClient is the longest client name in SWITCHBOARD_CLIENT. The gateway sends at most 64 bytes.
const maxClient = 256

// folders are the folders of a spawn: the unit's own folder, its working folder, and the folder of the session's
// sidecar sockets, or "" for a build.
type folders struct{ dir, work, sockets string }

// command gives the kind's command that a spawn names, and the values and the SWITCHBOARD_ variables that the
// runner fills it in with.
func (s *Server) command(r *Request, k *Kind, f folders) (Command, Values, map[string]string, error) {
	project := filepath.Join(s.cfg.StateDir, "projects", r.Project)
	if r.Builder != "" {
		return s.builder(r, k, project, f.work)
	}
	session, name := r.Session, r.Project
	if r.Probe {
		session, name = "probe", r.Kind
	}
	home := filepath.Join(f.dir, "home")
	values := Values{"{session}": session, "{project}": name, "{workspace}": f.work, "{home}": home}
	base := map[string]string{"SWITCHBOARD_PROJECT": name, "SWITCHBOARD_WORKDIR": f.work, "SWITCHBOARD_HOME": home}
	for sc := range k.Sidecars {
		path := filepath.Join(f.sockets, sc+".sock")
		values["{sidecar."+sc+".socket}"], base[SidecarVar(sc)] = path, path
	}
	if r.Endpoint != "" {
		base["SWITCHBOARD_ENDPOINT"] = r.Endpoint
	}
	if r.Probe {
		base["SWITCHBOARD_PROBE"] = "1"
	} else {
		base["SWITCHBOARD_SESSION"], base["SWITCHBOARD_CLIENT"] = r.Session, r.Client
		base["SWITCHBOARD_SAMPLES"] = filepath.Join(project, "samples")
	}
	switch c, ok := k.Sidecars[r.Sidecar]; {
	case r.Sidecar != "" && !ok:
		return Command{}, nil, nil, fmt.Errorf("kind %s has no sidecar %q in the runner's config", r.Kind, r.Sidecar)
	case r.Sidecar != "":
		return c, values, base, nil
	}
	// An endpoint without a server of its own runs the kind's server. Only those with one have a probe of their own.
	e, ok := k.Endpoints[r.Endpoint]
	switch {
	case ok:
		return e.Server, values, base, nil
	case r.Endpoint != "" && r.Probe:
		return Command{}, nil, nil, fmt.Errorf("kind %s has no endpoint %q with a server in the runner's config", r.Kind, r.Endpoint)
	}
	return k.Server, values, base, nil
}

// BuildValues are the values of a builder's templates: each var as {<var>}, and the build's out and src folders in
// its folder work.
func BuildValues(work string, vars map[string]string) Values {
	values := Values{"{out}": filepath.Join(work, "out"), "{src}": filepath.Join(work, "src")}
	for k, v := range vars {
		values["{"+k+"}"] = v
	}
	return values
}

// builder gives the kind's builder that a build names, with the values of its templates. The runner checks each
// var that the build sends.
func (s *Server) builder(r *Request, k *Kind, project, work string) (Command, Values, map[string]string, error) {
	var c *Command
	var err error
	want := []string{VarCommit}
	switch r.Builder {
	case BuilderCache:
		c, want = k.Cache, []string{VarSample, VarName, VarSHA256}
		sample, samples := r.Vars[VarSample], filepath.Join(project, "samples")
		switch {
		case !clean(sample) || !strings.HasPrefix(sample, samples+"/"):
			err = errors.New("the sample is not in the project's samples")
		case !store.ValidName(r.Vars[VarName]) || !hexRE.MatchString(r.Vars[VarSHA256]):
			err = errors.New("the sample's name or sha256 is not valid")
		}
	case BuilderView:
		c = k.View
		if !commitRE.MatchString(r.Vars[VarCommit]) {
			err = errors.New("the commit is not a full commit id")
		}
	}
	switch {
	case len(r.Vars) != len(want):
		return Command{}, nil, nil, fmt.Errorf("build: the vars of builder %s are %s", r.Builder, strings.Join(want, ", "))
	case err != nil:
		return Command{}, nil, nil, fmt.Errorf("build: %w", err)
	case c == nil:
		return Command{}, nil, nil, fmt.Errorf("kind %s has no %s builder in the runner's config", r.Kind, r.Builder)
	}
	return *c, BuildValues(work, r.Vars), nil, nil
}
