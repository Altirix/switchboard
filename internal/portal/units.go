package portal

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	unitscap "github.com/Altirix/switchboard/internal/cap/units"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

// unitRow is a unit as the portal shows it (docs/portal.md, section 6g).
type unitRow struct {
	units.Unit
	// Kind is the part of the id before ":", such as "board".
	Kind string `json:"kind"`
	// State is "free", "held" or "parked".
	State string          `json:"state"`
	Claim *unitscap.Claim `json:"claim,omitempty"`
}

// unitProjects are the projects whose kind has the units capability.
func (p *Portal) unitProjects() []gateway.Project {
	has := map[string]bool{}
	for _, k := range p.srv.Kinds() {
		has[k.Name] = k.Has("units")
	}
	var out []gateway.Project
	for _, pr := range p.srv.Projects() {
		if has[pr.Kind] {
			out = append(out, pr)
		}
	}
	return out
}

// unitRows gives the units of a project with their claims.
func (p *Portal) unitRows(ctx context.Context, name string) ([]unitRow, error) {
	pr, err := p.project(name)
	if err != nil {
		return nil, err
	}
	list, err := p.opt.Units.Units(ctx, pr)
	if err != nil {
		return nil, err
	}
	claims, err := p.opt.Units.Claims(name)
	if err != nil {
		return nil, err
	}
	rows := make([]unitRow, 0, len(list))
	for _, u := range list {
		kind, _, _ := strings.Cut(u.ID, ":")
		row := unitRow{Unit: u, Kind: kind, State: "free"}
		for _, c := range claims {
			if c.Unit == u.ID {
				row.Claim, row.State = &c, "held"
				if !c.Parked.IsZero() {
					row.State = "parked"
				}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (p *Portal) apiUnits(w http.ResponseWriter, r *http.Request) {
	rows, err := p.unitRows(r.Context(), r.PathValue("project"))
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rows)
}

// breakClaim takes a unit from its holder, and audits it.
func (p *Portal) breakClaim(r *http.Request, project, unit string) error {
	if _, err := p.project(project); err != nil {
		return err
	}
	c, err := p.opt.Units.Break(project, unit)
	entry := gateway.AuditEntry{Project: project, Session: c.Session, Action: "unit.break", Target: unit}
	if err != nil {
		entry.Result, entry.Detail = "refused", err.Error()
	}
	p.audit(r, entry)
	return err
}

func (p *Portal) apiBreak(w http.ResponseWriter, r *http.Request) {
	if err := p.breakClaim(r, r.PathValue("project"), r.PathValue("unit")); err != nil {
		apiError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *Portal) unitsPage(w http.ResponseWriter, r *http.Request) {
	projects := p.unitProjects()
	project := r.URL.Query().Get("project")
	if project == "" && len(projects) > 0 {
		project = projects[0].Name
	}
	data := map[string]any{"Projects": projects, "Project": project}
	if project != "" {
		rows, err := p.unitRows(r.Context(), project)
		if err != nil {
			p.render(w, r, statusOf(err), "notfound", "Not found", "units", "That project does not exist, or its units cannot be read.")
			return
		}
		data["Units"] = rows
	}
	p.render(w, r, http.StatusOK, "units", "Units", "units", data)
}

func (p *Portal) breakForm(w http.ResponseWriter, r *http.Request) {
	project := r.PostFormValue("project")
	back := "/" + p.cfg.Host + "/units?project=" + url.QueryEscape(project)
	switch err := p.breakClaim(r, project, r.PostFormValue("unit")); {
	case err == nil:
		p.redirect(w, r, back, "claim-broken")
	case statusOf(err) == http.StatusNotFound:
		p.redirect(w, r, back, "not-found")
	default:
		p.redirect(w, r, back, "refused")
	}
}
