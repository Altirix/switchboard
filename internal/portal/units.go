package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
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
	// ReservedFor is the client name or branch that the lead keeps the unit for.
	ReservedFor string `json:"reservedFor,omitempty"`
	// Ready is the branch and commit that unit_submit marked as ready for review.
	Ready *unitscap.Ready `json:"ready,omitempty"`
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
	claims, err := p.opt.Units.Claims(ctx, pr.Name)
	if err != nil {
		return nil, err
	}
	reserved, err := p.opt.Units.Reservations(ctx, name)
	if err != nil {
		return nil, err
	}
	ready, err := p.opt.Units.ReadyUnits(ctx, name)
	if err != nil {
		return nil, err
	}
	rows := make([]unitRow, 0, len(list))
	for _, u := range list {
		kind, _, _ := strings.Cut(u.ID, ":")
		row := unitRow{Unit: u, Kind: kind, State: "free"}
		if i := slices.IndexFunc(reserved, func(r unitscap.Reservation) bool { return r.Unit == u.ID }); i >= 0 {
			row.ReservedFor = reserved[i].For
		}
		if i := slices.IndexFunc(ready, func(r unitscap.Ready) bool { return r.Unit == u.ID }); i >= 0 {
			row.Ready = &ready[i]
		}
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
	answer(w, http.StatusOK, rows, err)
}

// breakSaveTimeout bounds the save and push of the holder's work before a break.
const breakSaveTimeout = 2 * time.Minute

// breakClaim saves the holder's work, takes the unit from its holder, and audits it.
func (p *Portal) breakClaim(r *http.Request, name, unit string) error {
	pr, err := p.project(name)
	if err != nil {
		return err
	}
	project := pr.Name
	ctx, cancel := context.WithTimeout(r.Context(), breakSaveTimeout)
	defer cancel()
	live := func(id string) (*gateway.Session, bool) { return p.srv.LiveSession(project, id) }
	c, note, err := p.opt.Units.BreakAfterSave(ctx, live, project, unit)
	return p.record(r, gateway.AuditEntry{Project: project, Session: c.Session, Action: "unit.break", Target: unit, Detail: note}, "refused", err)
}

func (p *Portal) apiBreak(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.breakClaim(r, r.PathValue("project"), r.PathValue("unit")))
}

// clearReady drops a unit's ready mark after the owner's review, and audits it.
func (p *Portal) clearReady(r *http.Request, project, unit string) error {
	pr, err := p.project(project)
	if err != nil {
		return err
	}
	project = pr.Name
	had, err := p.opt.Units.ClearReady(r.Context(), project, unit)
	if err == nil && !had {
		err = fmt.Errorf("%w: %s is not ready for review", unitscap.ErrNotHeld, unit)
	}
	return p.record(r, gateway.AuditEntry{Project: project, Action: "unit.reviewed", Target: unit}, "refused", err)
}

func (p *Portal) apiClearReady(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.clearReady(r, r.PathValue("project"), r.PathValue("unit")))
}

// unitsPage is the data of the Units page: the projects with units, the one it shows, its units, its lead and the
// conflicts of its records.
type unitsPage struct {
	Projects  []gateway.Project
	Project   string
	Units     []unitRow
	Lead      *unitscap.Lead
	Conflicts []recordscap.FolderConflicts
}

func (p *Portal) unitsPage(w http.ResponseWriter, r *http.Request) {
	projects, project := p.pickProject(r, p.hasUnits)
	data := unitsPage{Projects: projects, Project: project}
	if project != "" {
		pr, err := p.project(project)
		var rows []unitRow
		if err == nil {
			rows, err = p.unitRows(r.Context(), pr.Name)
		}
		if err != nil {
			p.render(w, r, statusOf(err), "notfound", "Not found", "units", "That project does not exist, or its units cannot be read.")
			return
		}
		data.Units = rows
		if lead, err := p.opt.Units.LeadOf(r.Context(), pr.Name); err == nil {
			data.Lead = lead
		}
		if conflicts, err := p.conflictsOf(r.Context(), pr.Name); err == nil {
			data.Conflicts = conflicts
		}
	}
	p.render(w, r, http.StatusOK, "units", "Units", "units", data)
}

func (p *Portal) breakForm(w http.ResponseWriter, r *http.Request) {
	project := r.PostFormValue("project")
	back := p.link("/units?project=" + url.QueryEscape(project))
	var do func(*http.Request, string, string) error
	var done string
	switch r.PathValue("action") {
	case "break":
		do, done = p.breakClaim, "claim-broken"
	case "reviewed":
		do, done = p.clearReady, "reviewed"
	case "pick":
		do, done = p.pickRecord, "record-picked"
	default:
		p.notFound(w, r)
		return
	}
	switch err := do(r, project, r.PostFormValue("unit")); {
	case err == nil:
		p.redirect(w, r, back, done)
	case statusOf(err) == http.StatusNotFound:
		p.redirect(w, r, back, "not-found")
	default:
		p.redirect(w, r, back, "refused")
	}
}

// hasUnits reports whether a kind has the units capability.
func (p *Portal) hasUnits(kind string) bool { return p.hasCapability(kind, unitscap.Name) }

// hasCapability reports whether a kind has a capability.
func (p *Portal) hasCapability(kind, capability string) bool {
	return slices.ContainsFunc(p.srv.Kinds(), func(k gateway.KindInfo) bool { return k.Name == kind && k.Has(capability) })
}

// setLead makes a live session the lead of its project, or clears the lead when it is this session (docs/design.md,
// section 9.6). A token holder cannot make itself lead: only the portal can.
func (p *Portal) setLead(ctx context.Context, s gateway.SessionInfo, on bool) error {
	if p.opt.Units == nil || !p.hasUnits(s.Kind) {
		return badRequest("the session's kind has no units")
	}
	if !on {
		lead, err := p.opt.Units.LeadOf(ctx, s.Project)
		if err != nil || lead == nil || lead.Session != s.Session {
			return errors.Join(err, badRequest("the session is not the lead"))
		}
		return p.opt.Units.SetLead(ctx, s.Project, "", "")
	}
	if s.State == gateway.StateParked || s.State == gateway.StateEnding || s.State == gateway.StateEnded {
		return badRequest("only a live session can be the lead")
	}
	return p.opt.Units.SetLead(ctx, s.Project, s.Session, s.Branch())
}

func (p *Portal) unitRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("GET /api/v1/projects/{project}/units", p.apiUnits)
	m.HandleFunc("DELETE /api/v1/projects/{project}/claims/{unit...}", p.apiBreak)
	m.HandleFunc("POST /api/v1/sessions/{id}/lead", p.apiSessionDo("lead"))
	m.HandleFunc("DELETE /api/v1/sessions/{id}/lead", p.apiSessionDo("unlead"))
	m.HandleFunc("DELETE /api/v1/projects/{project}/ready/{unit...}", p.apiClearReady)
	m.HandleFunc("GET "+h+"/units", p.unitsPage)
	m.HandleFunc("POST "+h+"/units/{action}", p.breakForm)
}
