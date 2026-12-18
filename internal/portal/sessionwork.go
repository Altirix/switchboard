package portal

import (
	"context"
	"net/http"
	"time"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
)

// inspectTimeout bounds the git commands that read a session's clone for its page.
const inspectTimeout = 5 * time.Second

// sessionWork adds the Commits and Workspace cards of the session page to data, and the arguments of its calls
// when the owner asks for them. Showing the arguments is audited (docs/portal.md, PD12).
func (p *Portal) sessionWork(r *http.Request, s gateway.SessionInfo, data map[string]any) {
	if r.URL.Query().Get("args") == "1" {
		data["Args"] = true
		p.audit(r, gateway.AuditEntry{Project: s.Project, Session: s.Session, Action: "session.arguments", Target: s.Session})
	}
	if ws, ok := s.Capabilities["workspace"].(map[string]any); ok {
		data["Start"], _ = ws["start"].(string)
	}
	if pr, err := p.gitProject(s.Project); err == nil {
		if b := s.Branch(); b != "" {
			data["Compare"] = compareLink(pr.Repo, pr.BaseBranch, b)
		}
	}
	live, ok := p.srv.LiveSession(s.Project, s.Session)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inspectTimeout)
	defer cancel()
	d, ok, err := workspace.Inspect(ctx, live)
	switch {
	case err != nil:
		data["WorkError"] = err.Error()
	case ok:
		data["Work"] = d
	}
}
