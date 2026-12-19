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

// BuilderCommand gives the builder that a build names, cache's or view's, with the values of its templates. samples
// is the project's samples folder, and work the build's folder. It checks each var that the build sends: the sample is
// in samples, the name is a sample's name, and the sum and the commit are hex.
func BuilderCommand(builder string, cache, view *Command, samples, work string, vars map[string]string) (Command, Values, error) {
	var c *Command
	var err error
	want := []string{VarCommit}
	switch builder {
	case BuilderCache:
		c, want = cache, []string{VarSample, VarName, VarSHA256}
		switch sample := vars[VarSample]; {
		case !Clean(sample) || !strings.HasPrefix(sample, samples+"/"):
			err = errors.New("the sample is not in the project's samples")
		case !store.ValidName(vars[VarName]) || !hexRE.MatchString(vars[VarSHA256]):
			err = errors.New("the sample's name or sha256 is not valid")
		}
	case BuilderView:
		c = view
		if !commitRE.MatchString(vars[VarCommit]) {
			err = errors.New("the commit is not a full commit id")
		}
	default:
		return Command{}, nil, fmt.Errorf("builder %q is not known", builder)
	}
	switch {
	case len(vars) != len(want):
		return Command{}, nil, fmt.Errorf("build: the vars of builder %s are %s", builder, strings.Join(want, ", "))
	case err != nil:
		return Command{}, nil, fmt.Errorf("build: %w", err)
	case c == nil:
		return Command{}, nil, fmt.Errorf("the kind has no %s builder in the runner's config", builder)
	}
	return *c, BuildValues(work, vars), nil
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
