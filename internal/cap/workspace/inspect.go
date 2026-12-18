package workspace

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// maxCommits is how many commits Inspect gives.
const maxCommits = 10

// Commit is one commit of a session's clone.
type Commit struct {
	ID      string    `json:"id"`
	Subject string    `json:"subject"`
	When    time.Time `json:"when"`
}

// Details is what the portal shows of a live session's clone: the last commits and how many files changed since
// the last commit.
type Details struct {
	Commits []Commit `json:"commits,omitempty"`
	Changed int      `json:"changed"`
}

// Inspect reads the last commits of a live session's clone, newest first, and counts its changed files. It changes
// nothing in the clone. ok is false when the session has no clone, such as before it binds or in scratch mode.
func Inspect(ctx context.Context, s *gateway.Session) (d Details, ok bool, err error) {
	st := get(s)
	st.mu.Lock()
	c := st.capability
	st.mu.Unlock()
	if c == nil {
		return Details{}, false, nil
	}
	g, work := c.repo(s), s.Workdir()
	head, err := g.RevParse(ctx, work, "HEAD")
	if err != nil {
		return Details{}, true, err
	}
	if head != "" {
		if d.Commits, err = commits(ctx, c, s, work); err != nil {
			return Details{}, true, err
		}
	}
	status, err := g.Run(ctx, work, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return Details{}, true, err
	}
	for line := range strings.SplitSeq(status, "\n") {
		if line != "" {
			d.Changed++
		}
	}
	return d, true, nil
}

// commits gives the last commits of the clone's HEAD, newest first.
func commits(ctx context.Context, c *Capability, s *gateway.Session, work string) ([]Commit, error) {
	log, err := c.repo(s).Run(ctx, work, "log", "-"+strconv.Itoa(maxCommits), "--format=%H%x09%ct%x09%s", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	var out []Commit
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			continue
		}
		unix, _ := strconv.ParseInt(f[1], 10, 64)
		out = append(out, Commit{ID: f[0], Subject: f[2], When: time.Unix(unix, 0).UTC()})
	}
	return out, nil
}
