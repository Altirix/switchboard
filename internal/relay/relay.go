// Package relay is the pull relay (docs/design.md, section 8.4). It runs where the deploy keys are, as its own
// user. It long-polls the gateway's events. On a new session commit it fetches the branch into a quarantine
// repository, checks it with the gate rules, and pushes it to the remote. It also brings the remote's base branch
// into the gateway's cache, so new sessions start from current code.
//
// The gateway never holds a key. The relay never runs code from a session: git runs with the safety options of
// package gitx, and every fetched object is checked.
package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/gitx"
	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/names"
)

// Config is the relay's config file.
type Config struct {
	// Gateway is the base address of the gateway's relay listener, such as "http://10.0.0.5:8412".
	Gateway string `json:"gateway"`
	// SecretFile holds the shared secret of the relay listener.
	SecretFile string `json:"secretFile"`
	// StateDir holds one quarantine repository for each project.
	StateDir string `json:"stateDir"`
	// Git is the git executable. Empty means "git" from PATH.
	Git string `json:"git,omitempty"`
	// SSHCommand is the ssh command for remotes, such as "ssh -i /run/keys/deploy -o IdentitiesOnly=yes".
	SSHCommand string `json:"sshCommand,omitempty"`
	// SSHCommands sets the ssh command of one project, for one deploy key for each repository.
	SSHCommands map[string]string `json:"sshCommands,omitempty"`
	// DeployKeys makes an ed25519 deploy key for each project in <stateDir>/keys, and reports its public key to the
	// gateway. A project's key then goes with sshCommand, unless sshCommands names the project.
	DeployKeys bool `json:"deployKeys,omitempty"`
	// SyncEvery is the time between two syncs of every project. Zero means 5 minutes.
	SyncEvery conf.Duration `json:"syncEvery,omitempty"`
	// MaxCommits is the most new commits of one push. The gate checks each of them. Zero means
	// gate.DefaultMaxCommits.
	MaxCommits int `json:"maxCommits,omitempty"`
}

// LoadConfig reads and checks the config file.
func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the command line of the service.
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	return ParseConfig(b)
}

// ParseConfig reads and checks a config. Unknown fields are errors. It checks the config only: it reads no file, so
// the secret file and the state folder are checked when the relay starts. The error joins every problem that it finds.
func ParseConfig(b []byte) (Config, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var c Config
	if err := d.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if err := c.check(); err != nil {
		return Config{}, err
	}
	c.Gateway = strings.TrimSuffix(c.Gateway, "/")
	if c.SyncEvery <= 0 {
		c.SyncEvery = conf.Duration(5 * time.Minute)
	}
	return c, nil
}

// check gives every problem of the config, joined.
func (c *Config) check() error {
	var errs []error
	problem := func(p string) { errs = append(errs, errors.New("config: "+p)) }
	if u, err := url.Parse(c.Gateway); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		problem(fmt.Sprintf("gateway %q is not an http or https address", c.Gateway))
	}
	if !filepath.IsAbs(c.SecretFile) {
		problem("secretFile must be an absolute path")
	}
	if !filepath.IsAbs(c.StateDir) {
		problem("stateDir must be an absolute path")
	}
	if c.MaxCommits < 0 {
		problem("maxCommits must not be negative")
	}
	if c.DeployKeys && strings.ContainsAny(c.StateDir, "'\n") {
		problem("with deployKeys, stateDir must hold no quote and no new line")
	}
	if c.DeployKeys && slices.Contains(strings.Fields(c.SSHCommand), "-i") {
		problem("with deployKeys, sshCommand must name no key: the relay adds each project's key")
	}
	return errors.Join(errs...)
}

// Relay is one running relay.
type Relay struct {
	cfg    Config
	secret string
	git    gitx.Git
	http   *http.Client
	log    *slog.Logger
	// Retry is the wait after a failed events request. New sets it to 2 seconds.
	Retry time.Duration
	// remoteWait is the longest time of one git command against a remote. Zero means remoteTimeout.
	remoteWait time.Duration

	mu       sync.Mutex
	projects map[string]gateway.RelayProject
	// reported holds the public key that this gateway run has from each project.
	reported map[string]string
}

// New makes a relay. It reads the secret file.
func New(cfg Config, log *slog.Logger) (*Relay, error) {
	b, err := os.ReadFile(cfg.SecretFile)
	if err != nil {
		return nil, fmt.Errorf("relay secret: %w", err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Relay{
		cfg:      cfg,
		secret:   strings.TrimSpace(string(b)),
		git:      gitx.Git{Path: cfg.Git, Name: "switchboard relay", Email: "relay@localhost"},
		http:     &http.Client{Timeout: 2 * time.Minute},
		log:      log,
		projects: map[string]gateway.RelayProject{},
		reported: map[string]string{},
		Retry:    2 * time.Second,
	}, nil
}

// Run relays until ctx ends.
func (r *Relay) Run(ctx context.Context) error {
	epoch, last := "", int64(0)
	var nextSync time.Time
	for ctx.Err() == nil {
		if epoch == "" {
			// A gateway run that this relay did not read: answer what waits in its log, then go on from its newest
			// event and look at every branch, so nothing is missed.
			var err error
			if epoch, last, err = r.catchUp(ctx); err != nil {
				r.wait(ctx, "cannot reach the gateway", err)
				continue
			}
			nextSync = time.Time{}
			// The new gateway run may have lost no key, but a report costs little: report each key again.
			r.mu.Lock()
			clear(r.reported)
			r.mu.Unlock()
		}
		if time.Now().After(nextSync) {
			r.syncAll(ctx)
			nextSync = time.Now().Add(time.Duration(r.cfg.SyncEvery))
		}
		ev, err := r.events(ctx, last)
		if err != nil {
			r.wait(ctx, "cannot read events", err)
			continue
		}
		if ev.Epoch != epoch {
			r.log.Info("the gateway restarted; looking at every branch again")
			epoch = ""
			continue
		}
		if len(ev.Events) > 0 && ev.Events[0].Seq > last+1 {
			// The gateway's log dropped events that this relay did not read. A sync of every project finds the
			// branches of those events.
			r.log.Info("the relay fell behind the gateway's events; looking at every branch again")
			nextSync = time.Time{}
		}
		for _, e := range ev.Events {
			r.handle(ctx, e)
		}
		last = ev.Last
	}
	return nil
}

func (r *Relay) wait(ctx context.Context, msg string, err error) {
	if ctx.Err() != nil {
		return
	}
	r.log.Warn(msg, "error", err.Error())
	select {
	case <-ctx.Done():
	case <-time.After(r.Retry):
	}
}

func (r *Relay) handle(ctx context.Context, e gateway.Event) {
	switch e.Type {
	case gateway.EventProjectAdded, gateway.EventProjectUpdated:
		// A changed project may have a new remote: the sync fetches from the repo that the gateway lists now.
		r.refreshAndReportKeys(ctx)
		r.syncReport(ctx, e.Project, 0)
	case gateway.EventProjectRemoved:
		r.removeKey(e.Project)
	case gateway.EventAccessCheckRequested:
		r.accessReport(ctx, e.Project, e.Seq)
	case gateway.EventKeyRotationRequested:
		r.rotateKey(ctx, e.Project, e.Seq)
	case gateway.EventSyncRequested:
		r.syncReport(ctx, e.Project, e.Seq)
	case gateway.EventBranchUpdated:
		r.pushReport(ctx, e.Project, e.Branch)
	default:
	}
}

// syncAll syncs every project. It also pushes every session branch that the remote does not have.
func (r *Relay) syncAll(ctx context.Context) {
	if !r.refreshAndReportKeys(ctx) {
		return
	}
	for _, p := range r.projectList() {
		r.syncReport(ctx, p.Name, 0)
		branches, err := r.sessionBranches(ctx, p)
		if err != nil {
			r.log.Warn("cannot list the session branches", "project", p.Name, "error", err.Error())
			continue
		}
		for _, b := range branches {
			r.pushReport(ctx, p.Name, b)
		}
	}
}

// refreshAndReportKeys reads the projects, then makes and reports their keys. It tells whether it read them.
func (r *Relay) refreshAndReportKeys(ctx context.Context) bool {
	err := r.refresh(ctx)
	if err != nil {
		r.log.Warn("cannot read the projects", "error", err.Error())
	}
	r.reportKeys(ctx)
	return err == nil
}

func (r *Relay) projectList() []gateway.RelayProject {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Collect(maps.Values(r.projects))
}

func (r *Relay) project(name string) (gateway.RelayProject, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.projects[name]
	return p, ok
}

func (r *Relay) refresh(ctx context.Context) error {
	var ps []gateway.RelayProject
	if err := r.getJSON(ctx, "/v1/projects", &ps); err != nil {
		return err
	}
	m := make(map[string]gateway.RelayProject, len(ps))
	for _, p := range ps {
		// The name goes into paths and into the ssh command, and the branches into git's arguments: take only what
		// the gateway itself accepts.
		if !names.Valid(p.Name) || slices.ContainsFunc(append([]string{p.BaseBranch}, p.Protected...), func(b string) bool { return !gate.ValidBranch(b) }) {
			r.log.Warn("ignored a project with a name or a branch that is not valid", "project", logtext.Clean(p.Name))
			continue
		}
		m[p.Name] = p
	}
	r.mu.Lock()
	r.projects = m
	r.mu.Unlock()
	return nil
}

// syncReport syncs a project and reports it. answers is the seq of the request that it answers, or 0.
func (r *Relay) syncReport(ctx context.Context, name string, answers int64) {
	p, ok := r.project(name)
	if !ok {
		return
	}
	base, err := r.sync(ctx, p)
	if err != nil {
		r.log.Warn("sync failed", "project", name, "error", err.Error())
		// The waiting session starts from the cache as it is.
		r.report(ctx, gateway.Report{Type: gateway.EventSynced, Project: name, Detail: "failed: " + err.Error(), Answers: answers})
		return
	}
	r.report(ctx, gateway.Report{Type: gateway.EventSynced, Project: name, Commit: base, Answers: answers})
}

func (r *Relay) pushReport(ctx context.Context, name, branch string) {
	p, ok := r.project(name)
	if !ok && r.refresh(ctx) == nil {
		p, ok = r.project(name)
	}
	if !ok {
		return
	}
	commit, refusal, err := r.push(ctx, p, branch)
	switch {
	case err != nil:
		r.log.Warn("push failed", "project", name, "branch", branch, "error", err.Error())
		r.report(ctx, gateway.Report{Type: gateway.EventPushRefused, Project: name, Branch: branch, Commit: commit, Detail: err.Error()})
	case refusal != "":
		r.log.Warn("push refused", "project", name, "branch", branch, "commit", commit, "reason", refusal)
		r.report(ctx, gateway.Report{Type: gateway.EventPushRefused, Project: name, Branch: branch, Commit: commit, Detail: refusal})
	case commit != "":
		r.log.Info("pushed", "project", name, "branch", branch, "commit", commit)
		r.report(ctx, gateway.Report{Type: gateway.EventBranchPushed, Project: name, Branch: branch, Commit: commit})
	}
}

// The gateway's API.

func (r *Relay) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.Gateway+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		msg, _ := guard.ReadAll(resp.Body, 1000)
		_ = resp.Body.Close()
		return nil, &StatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(msg))}
	}
	return resp, nil
}

// StatusError is a reply of the gateway that is not a success.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string { return fmt.Sprintf("gateway: HTTP %d: %s", e.Status, e.Body) }

func (r *Relay) getJSON(ctx context.Context, path string, v any) error {
	resp, err := r.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v); err != nil {
		return fmt.Errorf("gateway %s: %w", path, err)
	}
	return nil
}

func (r *Relay) events(ctx context.Context, since int64) (gateway.Events, error) {
	var ev gateway.Events
	err := r.getJSON(ctx, fmt.Sprintf("/v1/events?since=%d", since), &ev)
	return ev, err
}

// report sends a report to the gateway. It tells whether the gateway took it.
func (r *Relay) report(ctx context.Context, rep gateway.Report) bool {
	b, _ := json.Marshal(rep) // A Report holds only strings and numbers, so it always encodes.
	resp, err := r.do(ctx, http.MethodPost, "/v1/reports", bytes.NewReader(b))
	if err != nil {
		r.log.Warn("cannot report to the gateway", "type", rep.Type, "project", rep.Project, "error", err.Error())
		return false
	}
	_ = resp.Body.Close()
	return true
}
