// Package remote is the remote runner (docs/design.md, section 6.6). A remote runner runs on another host than the
// gateway. It opens one TLS connection to the gateway, says who it is with a token, and then serves an HTTP/2 API to
// the gateway over that same connection: the gateway sends requests, the runner answers them. So the gateway's host
// opens no connection.
//
// The runner's own config holds each kind's command, environment, sidecars and limits. The gateway sends only the
// kind, the project, the session and the client's name. A request that holds anything more, such as a command, is
// refused: a gateway that is taken over cannot run another command on the runner's host.
//
// This package has both ends: the runner (Agent) and the gateway's side of the API (Client, Accept).
package remote

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/runner"
)

// Protocol is the version of the connection's protocol. The gateway refuses a runner with another one.
const Protocol = 1

// The paths of the runner's API. The gateway calls them over the connection that the runner opened.
const (
	// PathStart starts a session's server, or a probe. The header HeaderStart holds the StartRequest. The request's
	// body is the server's standard input, and the response's body is its standard output.
	PathStart = "/v1/start"
	// PathAttach takes a session's server again, on a new stream, after its stream broke. The header HeaderStart
	// holds the session's StartRequest.
	PathAttach = "/v1/attach"
	// PathSignal sends a signal to a unit that the runner started. The body is a SignalRequest.
	PathSignal = "/v1/signal"
	// PathEnd stops a session's sidecars. With EndRequest.Remove, it also deletes the session's folders.
	PathEnd = "/v1/end"
	// PathUsage gives the memory and CPU of a unit, as child.Usage. The query holds the unit.
	PathUsage = "/v1/usage"
	// PathLogs streams the lines that a session's sidecars write, one SidecarLine of JSON a line. The body is the
	// session's StartRequest: the gateway opens the stream before the first start, so it gets every line.
	PathLogs = "/v1/logs"
	// PathView carries a connection to a session's sidecar socket, such as a display's WebSocket. The header HeaderView
	// holds the ViewRequest. The request's body goes to the socket, and the socket's output is the response's body.
	PathView = "/v1/view"
	// PathBind makes a path read only, or writable again, in each unit of a session. The body is a BindRequest.
	PathBind = "/v1/bind"
	// PathPause stops the processes of a session's units while the gateway reads the session's files. The header
	// HeaderPause holds the PauseRequest. The answer starts once they are stopped, and they go on when the request's body
	// ends. Then the body of the answer is pauseHeld: without it, they did not stand still to the end.
	PathPause = "/v1/pause"
	// PathBuild runs a build and answers when it ends, with a BuildResult. The body is a BuildRequest. When the
	// gateway cancels the request, the runner kills the build.
	PathBuild = "/v1/build"
)

// HeaderStart holds the StartRequest of PathStart, as JSON. HeaderUnit holds the unit that the runner started.
const (
	HeaderStart = "Switchboard-Start"
	HeaderUnit  = "Switchboard-Unit"
	HeaderView  = "Switchboard-View"
	HeaderPause = "Switchboard-Pause"
)

// MinToken is the shortest token, in characters.
const MinToken = 32

// maxLine is the longest line of the greeting.
const maxLine = 1 << 16

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	sessionRE = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
)

// ValidName reports whether s may name a runner or a kind: 1 to 63 of a-z, 0-9 and -, not starting with -.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// services are the ids that are no session ids, in lower case: the unit of such a session would have the name of a
// service of Switchboard, such as switchboard-relay.service, and a signal to the unit would reach the service.
var services = []string{"gateway", "relay", "runner"}

// sessionID gives s when it is a session id, for a path or a log line. The gateway sent it: the check is here again,
// where it becomes a folder's name, and the cleaning keeps a log line whole whatever a later change lets through.
func sessionID(s string) (string, bool) {
	if !sessionRE.MatchString(s) || slices.Contains(services, strings.ToLower(s)) {
		return "", false
	}
	return logtext.Clean(s), true
}

// projectName gives s when it names a project, for a path or a log line. The check is here again, where the name
// becomes a folder's name, as for sessionID.
func projectName(s string) (string, bool) {
	if !nameRE.MatchString(s) {
		return "", false
	}
	return logtext.Clean(s), true
}

// Hello is the first line that the runner sends on a new connection, as JSON.
type Hello struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	Protocol int    `json:"protocol"`
	// Version is the runner's build, for the portal.
	Version string `json:"version"`
	// Grace is how long the runner keeps its sessions when the connection drops.
	Grace time.Duration `json:"grace"`
	// Kinds are the kinds that the runner offers, by name.
	Kinds map[string]Offer `json:"kinds"`
	// Shared is true for the runner on the gateway's own host, whose sessions work in the gateway's folders.
	Shared bool `json:"shared,omitempty"`
}

// Offer is what the runner tells the gateway about one of its kinds.
type Offer struct {
	// Cap is the cap of each unit of the kind. The owner may set lower limits in the portal.
	Cap runner.Limits `json:"cap"`
	// Sidecars are the names of the kind's sidecars, in order.
	Sidecars []string `json:"sidecars,omitempty"`
	// Endpoints are the names of the kind's endpoints that run a server of their own, in order.
	Endpoints []string `json:"endpoints,omitempty"`
}

// Welcome is the gateway's answer to Hello, one line of JSON. An empty Error lets the runner in: the connection then
// carries HTTP/2, with the gateway as the client.
type Welcome struct {
	Error string `json:"error,omitempty"`
}

// StartRequest is all that the gateway may say about a start. The runner fills in the rest from its own config.
type StartRequest struct {
	Kind string `json:"kind"`
	// Project and Session name the session. A probe has neither.
	Project string `json:"project,omitempty"`
	Session string `json:"session,omitempty"`
	Probe   bool   `json:"probe,omitempty"`
	// Endpoint names the kind's endpoint whose server runs, when it has one of its own in the runner's config. The
	// project's own endpoint, and an endpoint that runs the kind's server, have none.
	Endpoint string `json:"endpoint,omitempty"`
	// Client is the client's name, for SWITCHBOARD_CLIENT.
	Client string `json:"client,omitempty"`
	// Limits are the owner's limits. The runner's cap wins where they are higher.
	Limits runner.Limits `json:"limits,omitzero"`
	// Grace is how long systemd waits after SIGTERM before SIGKILL.
	Grace time.Duration `json:"grace,omitempty"`
	// Workdir and Locked are for a shared runner only. Workdir is the session's working folder, in its session
	// folder: "" is the folder's work. Locked are paths in it that the units see read only from their start, such as
	// the units that the session does not hold.
	Workdir string   `json:"workdir,omitempty"`
	Locked  []string `json:"locked,omitempty"`
}

// BindRequest makes a path read only in each unit of a live session, or writable again. A shared runner only.
type BindRequest struct {
	Session  string `json:"session"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// PauseRequest names the session of PathPause. A shared runner only.
type PauseRequest struct {
	Session string `json:"session"`
}

// pauseHeld is the answer of PathPause after a pause that held until the gateway ended it.
const pauseHeld = "held"

// BuildRequest runs a builder of a kind for a project, in the build folder of ID. A shared runner only. The runner
// takes the builder's command from its own config, and checks each var.
type BuildRequest struct {
	Kind    string            `json:"kind"`
	Project string            `json:"project"`
	ID      string            `json:"id"`
	Builder string            `json:"builder"`
	Vars    map[string]string `json:"vars,omitempty"`
}

// BuildResult is the answer of PathBuild, once the build has ended. Exit is -1 when the builder did not exit by
// itself.
type BuildResult struct {
	Exit int `json:"exit"`
}

// SignalRequest asks the runner to send TERM or KILL to a unit that it started.
type SignalRequest struct {
	Unit   string `json:"unit"`
	Signal string `json:"signal"`
}

// ViewRequest names the sidecar socket of PathView.
type ViewRequest struct {
	Session string `json:"session"`
	Sidecar string `json:"sidecar"`
}

// ParseView reads a ViewRequest. Unknown fields are refused, as for a start.
func ParseView(b []byte) (ViewRequest, error) {
	var r ViewRequest
	if err := conf.Decode(b, &r); err != nil {
		return ViewRequest{}, fmt.Errorf("view: %w", err)
	}
	if !sessionRE.MatchString(r.Session) || !ValidName(r.Sidecar) {
		return ViewRequest{}, errors.New("view: a session id and a sidecar name are required")
	}
	return r, nil
}

// EndRequest stops a session's sidecars. Remove also deletes its folders: the session has ended.
type EndRequest struct {
	Session string `json:"session"`
	Remove  bool   `json:"remove,omitempty"`
	// Open is the session's project. With it, a shared runner opens the session's folder to the gateway, also when it
	// does not know the session any more: the gateway reads and deletes the folder itself.
	Open string `json:"open,omitempty"`
}

// SidecarLine is one line that a sidecar wrote.
type SidecarLine struct {
	Sidecar string `json:"sidecar"`
	Line    string `json:"line"`
}

// maxClient is the longest client name that the runner passes on.
const maxClient = 128

// ParseStart reads a StartRequest strictly: a field that it does not know, such as a command, is an error.
func ParseStart(b []byte) (StartRequest, error) {
	var r StartRequest
	if err := conf.Decode(b, &r); err != nil {
		return StartRequest{}, fmt.Errorf("start request: %w", err)
	}
	return r, r.check()
}

// check refuses a start that is not well formed.
func (r *StartRequest) check() error {
	switch {
	case !ValidName(r.Kind):
		return fmt.Errorf("kind %q is not a name", r.Kind)
	case r.Endpoint != "" && !runner.ShortName(r.Endpoint):
		return fmt.Errorf("endpoint %q is not a name", r.Endpoint)
	case r.Probe && (r.Project != "" || r.Session != ""):
		return errors.New("a probe has no project and no session")
	case !r.Probe && (!ValidName(r.Project) || !sessionRE.MatchString(r.Session)):
		return errors.New("a project and a session id are required")
	case len(r.Client) > maxClient:
		return fmt.Errorf("the client's name is longer than %d bytes", maxClient)
	case strings.ContainsFunc(r.Client, unicode.IsControl):
		return errors.New("the client's name holds a control character")
	case r.Grace < 0:
		return errors.New("grace is below zero")
	case r.Workdir != "" && !runner.Clean(r.Workdir):
		return errors.New("the working folder is not a clean absolute path")
	}
	for _, p := range r.Locked {
		if !runner.Clean(p) {
			return fmt.Errorf("locked path %q is not a clean absolute path", p)
		}
	}
	return runner.Limits{}.Allows(r.Limits) // Only the sign: the runner's cap wins over a higher limit.
}

// Clamp gives the limits of a unit: the owner's limit where it is set, else the cap, and never above the cap.
func Clamp(capLimits, owner runner.Limits) runner.Limits {
	l := capLimits.Apply(owner)
	l.MemoryMax = atMost(l.MemoryMax, capLimits.MemoryMax)
	l.TasksMax = atMost(l.TasksMax, capLimits.TasksMax)
	return l
}

// atMost gives v, but not more than a cap that is set.
func atMost(v, capValue int64) int64 {
	if capValue > 0 {
		return min(v, capValue)
	}
	return v
}
