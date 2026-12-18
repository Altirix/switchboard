package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: the httpoxy fix is in every Go version that builds this module.
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"

	"github.com/Altirix/switchboard/internal/logtext"
)

// RelayAPI is the HTTP API that the relay pulls from (docs/design.md, section 8.4). It is served on its own listener,
// and every request needs the shared secret as a bearer token.
//
//	GET  /v1/events?since=N         long-poll of the events after N
//	GET  /v1/projects               the projects whose kind uses the relay
//	GET  /v1/policy?project=&branch= the gate policy of one branch
//	POST /v1/reports                the relay's report on a sync or a push
//	     /v1/git/<project>/cache.git git smart HTTP for the project's cache
type RelayAPI struct {
	srv    *Server
	secret []byte
	// git is the absolute path of git, for the CGI handler.
	gitPath string
	// Poll is the longest wait of one events request. NewRelayAPI sets it to 25 seconds.
	Poll time.Duration
}

// NewRelayAPI makes the relay API with the secret from the config's secret file.
func (s *Server) NewRelayAPI() (*RelayAPI, error) {
	if s.cfg.Relay == nil {
		return nil, errors.New("the config has no relay listener")
	}
	secret, err := ReadSecret(s.cfg.Relay.SecretFile, "relay secret")
	if err != nil {
		return nil, err
	}
	git, err := exec.LookPath(gitx.Git{Path: s.cfg.Git}.Executable())
	if err != nil {
		return nil, fmt.Errorf("relay: %w", err)
	}
	return &RelayAPI{srv: s, secret: secret, gitPath: git, Poll: 25 * time.Second}, nil
}

// Events is the reply to GET /v1/events.
type Events struct {
	// Epoch names this run of the gateway. When it changes, the reader starts again from 0.
	Epoch  string  `json:"epoch"`
	Events []Event `json:"events"`
	// Last is the number of the newest event in Events. With no events, it is the number of the newest event at
	// or before since. The next request asks for the events after it.
	Last int64 `json:"last"`
}

// RelayProject is a project as the relay sees it.
type RelayProject struct {
	Name       string   `json:"name"`
	Repo       string   `json:"repo"`
	BaseBranch string   `json:"baseBranch"`
	Protected  []string `json:"protected"`
}

// Report is what the relay posts to /v1/reports.
type Report struct {
	// Type is EventSynced, EventBranchPushed, EventPushRefused, EventDeployKey, EventAccessChecked or
	// EventKeyRotationFailed.
	Type    string `json:"type"`
	Project string `json:"project"`
	Branch  string `json:"branch,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Answers is the seq of the sync_requested event that a synced report answers, or of the
	// access_check_requested event that an access_checked report answers, or of the key_rotation_requested event that
	// a deploy_key or key_rotation_failed report answers. A sync that no session asked for has 0.
	Answers int64 `json:"answers,omitempty"`
}

func (a *RelayAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(token), a.secret) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="switchboard relay"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	defer a.srv.relayCall()()
	switch {
	case r.URL.Path == "/v1/events" && r.Method == http.MethodGet:
		a.events(w, r)
	case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, a.projects())
	case r.URL.Path == "/v1/policy" && r.Method == http.MethodGet:
		a.policy(w, r)
	case r.URL.Path == "/v1/reports" && r.Method == http.MethodPost:
		a.report(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/git/"):
		a.git(w, r)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	writeBody(w, status, append(b, '\n'), err)
}

func (a *RelayAPI) events(w http.ResponseWriter, r *http.Request) {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil || since < 0 {
		http.Error(w, "since must be a number of 0 or more", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.Poll)
	defer cancel()
	events := a.srv.EventsSince(ctx, since)
	// Last must not pass an event that the reply leaves out: one may arrive after EventsSince gives its list.
	last := min(since, a.srv.LastEvent())
	if n := len(events); n > 0 {
		last = events[n-1].Seq
	} else {
		events = []Event{}
	}
	writeJSON(w, http.StatusOK, Events{Epoch: a.srv.Epoch(), Events: events, Last: last})
}

// relayed gives the project when its kind uses the relay.
func (a *RelayAPI) relayed(name string) (*project, bool) {
	p := a.srv.project(name)
	if p == nil || !p.kind.Has("relay") {
		return nil, false
	}
	return p, true
}

func (a *RelayAPI) projects() []RelayProject {
	out := []RelayProject{}
	for _, p := range a.srv.Projects() {
		if rp, ok := a.relayed(p.Name); ok {
			out = append(out, RelayProject{Name: p.Name, Repo: p.Repo, BaseBranch: p.BaseBranch, Protected: rp.ProtectedBranches()})
		}
	}
	return out
}

// policy gives the gate policy of a branch. A session may change any path of its branch, except where a
// capability denies it: the units capability denies the paths of units that the branch does not hold.
func (a *RelayAPI) policy(w http.ResponseWriter, r *http.Request) {
	p, ok := a.relayed(r.URL.Query().Get("project"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	branch := r.URL.Query().Get("branch")
	pol := gate.Policy{Protected: p.ProtectedBranches(), AllowedBranch: branch, AllPaths: true}
	if err := pol.Validate(); err != nil || !gate.ValidBranch(branch) {
		http.Error(w, fmt.Sprintf("no session may push %q", branch), http.StatusForbidden)
		return
	}
	for _, pp := range hooks[PolicyProvider](p.kind.caps) {
		if err := pp.Policy(p.Project, branch, &pol); err != nil {
			http.Error(w, "policy: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	writeJSON(w, http.StatusOK, pol)
}

func (a *RelayAPI) report(w http.ResponseWriter, r *http.Request) {
	var rep Report
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&rep); err != nil {
		http.Error(w, "report: "+err.Error(), http.StatusBadRequest)
		return
	}
	pr, ok := a.relayed(rep.Project)
	if !ok {
		http.NotFound(w, r)
		return
	}
	project := pr.Name // The stored name, so that no request value builds a path.
	rep.Project = project
	rep.Detail = rep.Detail[:min(len(rep.Detail), 4000)]
	var err error
	switch rep.Type {
	case EventSynced, EventBranchPushed, EventPushRefused:
	case EventDeployKey:
		err = a.srv.setDeployKey(project, rep.Detail)
	case EventAccessChecked:
		err = a.srv.setAccessCheck(project, rep.Answers, rep.Detail)
	case EventKeyRotationFailed:
		err = a.srv.setRotationFailed(project, rep.Answers, rep.Detail)
	default:
		err = errors.New("unknown type")
	}
	if err != nil {
		http.Error(w, "report: "+err.Error(), http.StatusBadRequest)
		return
	}
	a.srv.relays.note(rep, a.srv.opt.Now().UTC())
	e := a.srv.Emit(Event{
		Type: rep.Type, Project: rep.Project, Branch: rep.Branch, Commit: rep.Commit, Detail: rep.Detail,
		Answers: rep.Answers,
	})
	a.srv.opt.Log.Info("relay report", "type", logtext.Clean(e.Type), "project", logtext.Clean(e.Project),
		"branch", logtext.Clean(e.Branch), "commit", logtext.Clean(e.Commit), "detail", logtext.Clean(e.Detail))
	w.WriteHeader(http.StatusNoContent)
}

// git serves git smart HTTP for one project's cache with git http-backend. The relay fetches session branches and
// pushes the remote's branches. The cache refuses deletes and updates that are not fast-forwards.
func (a *RelayAPI) git(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/git/")
	asked, tail, _ := strings.Cut(rest, "/")
	pr, ok := a.relayed(asked)
	if !ok || !strings.HasPrefix(tail, "cache.git/") || strings.Contains(tail, "..") {
		http.NotFound(w, r)
		return
	}
	name := pr.Name // The stored name, so that no request value builds the path.
	if receivePack(r, tail) && r.Header.Get(HeaderRemote) != RemoteID(pr.Repo) {
		// A sync that read the old remote must not fill the new cache.
		http.Error(w, "the project's repo changed: sync from the new repo", http.StatusConflict)
		return
	}
	g := gitx.Git{Path: a.srv.cfg.Git}
	if err := gitx.EnsureBare(r.Context(), g, cacheDir(a.srv.cfg.StateDir, name)); err != nil {
		a.srv.opt.Log.Error("cannot make the cache", "project", name, "error", err.Error())
		http.Error(w, "cannot make the cache", http.StatusInternalServerError)
		return
	}
	h := &cgi.Handler{
		Path: a.gitPath,
		Args: gitx.Args("-c", "http.receivepack=true", "-c", "http.uploadpack=true", "http-backend"),
		Root: "/v1/git",
		Env: append(g.Env(),
			"GIT_PROJECT_ROOT="+a.srv.cfg.StateDir+"/projects",
			"GIT_HTTP_EXPORT_ALL=1",
		),
		Stderr: &logWriter{log: a.srv.opt.Log, session: "relay-git"},
		Logger: slog.NewLogLogger(a.srv.opt.Log.Handler(), slog.LevelError),
	}
	h.ServeHTTP(w, r)
}

// receivePack reports whether a git request writes to the cache: the ref list for a push, or the push itself.
func receivePack(r *http.Request, tail string) bool {
	return strings.HasSuffix(tail, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
}
