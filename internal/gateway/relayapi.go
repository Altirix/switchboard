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

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gitx"

	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// RelayAPI is the HTTP API that the relay pulls from (docs/design.md, section 8.4, and package relayapi). It is served
// on its own listener, and every request needs the shared secret as a bearer token.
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

func (a *RelayAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(token), a.secret) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="switchboard relay"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	defer a.srv.relayCall()()
	switch {
	case r.URL.Path == "/v1/commands" && r.Method == http.MethodGet:
		a.commands(w, r)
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

func (a *RelayAPI) commands(w http.ResponseWriter, r *http.Request) {
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		http.Error(w, "after must be a number of 0 or more", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), a.Poll)
	defer cancel()
	cmds, err := a.srv.opt.State.WaitOutbox(ctx, after)
	if err != nil {
		http.Error(w, "outbox: "+err.Error(), http.StatusInternalServerError)
		return
	}
	out := relayapi.Commands{Commands: make([]relayapi.Command, len(cmds))}
	for i, c := range cmds {
		out.Commands[i] = relayapi.Command(c)
	}
	writeJSON(w, http.StatusOK, out)
}

// relayed gives the project when its kind uses the relay.
func (a *RelayAPI) relayed(name string) (*project, bool) {
	p := a.srv.project(name)
	if p == nil || !p.kind.Has("relay") {
		return nil, false
	}
	return p, true
}

func (a *RelayAPI) projects() []relayapi.Project {
	out := []relayapi.Project{}
	for _, p := range a.srv.Projects() {
		if rp, ok := a.relayed(p.Name); ok {
			out = append(out, relayapi.Project{ID: p.ID, Name: p.Name, Repo: p.Repo, BaseBranch: p.BaseBranch, Protected: rp.ProtectedBranches()})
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
	if err := p.policy(r.Context(), branch, &pol); err != nil {
		http.Error(w, "policy: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, pol)
}

// policy lets each capability of the project's kind add to the gate policy of a branch.
func (p *project) policy(ctx context.Context, branch string, pol *gate.Policy) error {
	for _, pp := range hooks[PolicyProvider](p.kind.caps) {
		if err := pp.Policy(ctx, p.Project, branch, pol); err != nil {
			return err
		}
	}
	return nil
}

func (a *RelayAPI) report(w http.ResponseWriter, r *http.Request) {
	var rep relayapi.Report
	if err := conf.DecodeFrom(http.MaxBytesReader(w, r.Body, 64<<10), &rep); err != nil {
		http.Error(w, "report: "+err.Error(), http.StatusBadRequest)
		return
	}
	switch err := a.srv.Report(r.Context(), rep); {
	case errors.Is(err, ErrNoRelay):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, "report: "+err.Error(), http.StatusBadRequest)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// Report takes a report of the relay: it keeps what the report changes and removes the command that it answers from
// the outbox, in one transaction, then emits it as an event. A project whose kind does not use the relay is
// ErrNoRelay.
func (s *Server) Report(ctx context.Context, rep relayapi.Report) error {
	pr, err := s.RelayProject(rep.Project)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoRelay, err)
	}
	rep.Project = pr.Name // The stored name, so that no request value builds a path.
	rep.Detail = rep.Detail[:min(len(rep.Detail), 4000)]
	err = s.opt.State.Update(ctx, func(tx *state.Tx) error {
		if err := s.applyReport(tx, rep); err != nil {
			return err
		}
		if rep.Command == 0 {
			return nil
		}
		_, err := tx.Ack(rep.Command)
		return err
	})
	if err != nil {
		return err
	}
	e := s.Emit(Event{
		Type: rep.Type, Project: rep.Project, Branch: rep.Branch, Commit: rep.Commit, Detail: rep.Detail,
		Answers: rep.Command,
	})
	s.opt.Log.Info("relay report", "type", logtext.Clean(e.Type), "project", logtext.Clean(e.Project),
		"branch", logtext.Clean(e.Branch), "commit", logtext.Clean(e.Commit), "detail", logtext.Clean(e.Detail))
	return nil
}

// applyReport keeps what a report of the relay changes, through the relay book.
func (s *Server) applyReport(tx *state.Tx, rep relayapi.Report) error {
	switch {
	case rep.Type == relayapi.ReportDone:
		return nil
	case s.opt.Relay == nil:
		return errors.New("the gateway keeps no relay reports")
	}
	return s.opt.Relay.Apply(tx, rep, s.opt.Now().UTC())
}

// ErrNoRelay says that the project's kind does not use the relay, so it has no relay state and no deploy key.
var ErrNoRelay = errors.New("the project's kind does not use the relay")

// RelayProject gives the project of a kind that uses the relay.
func (s *Server) RelayProject(name string) (Project, error) {
	p := s.project(name)
	if p == nil {
		return Project{}, fmt.Errorf("project %s: not found", name)
	}
	if !p.kind.Has("relay") {
		return Project{}, fmt.Errorf("project %s: %w", name, ErrNoRelay)
	}
	return p.Project, nil
}

// enqueue puts a command for the relay in the outbox when the project's kind uses the relay.
func (s *Server) enqueue(tx *state.Tx, p Project, command, branch string) error {
	if k := s.kinds[p.Kind]; k == nil || !k.Has("relay") {
		return nil
	}
	_, err := tx.Enqueue(state.Command{Type: command, Project: p.Name, Branch: branch})
	return err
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
	if receivePack(r, tail) && r.Header.Get(relayapi.HeaderRemote) != relayapi.RemoteID(pr.Repo) {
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
	// Git sends a push of over 1 MiB in chunks. Package cgi refuses that encoding, but the server has decoded it: the
	// body has no length, and http-backend reads it to its end.
	r.TransferEncoding = nil
	h.ServeHTTP(w, r)
}

// receivePack reports whether a git request writes to the cache: the ref list for a push, or the push itself.
func receivePack(r *http.Request, tail string) bool {
	return strings.HasSuffix(tail, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack"
}
