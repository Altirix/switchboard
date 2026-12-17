package portal

import (
	"net/http"

	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	"github.com/Altirix/switchboard/internal/gateway"
)

// recordRoutes are the endpoints of the records reducer's conflicts (docs/portal.md, section 6g). The units page
// shows the conflicts.
func (p *Portal) recordRoutes(m *http.ServeMux) {
	if p.opt.Records == nil {
		return
	}
	m.HandleFunc("GET /api/v1/projects/{project}/conflicts", p.apiConflicts)
	m.HandleFunc("POST /api/v1/projects/{project}/picks", p.apiPick)
}

// recordsProject gives the stored name of a project whose kind has the records capability.
func (p *Portal) recordsProject(name string) (string, error) {
	pr, err := p.project(name)
	if err == nil && (p.opt.Records == nil || !p.hasCapability(pr.Kind, recordscap.Name)) {
		err = errNoProject
	}
	return pr.Name, err
}

// conflictsOf gives the conflicts of the lead's last merge of records.
func (p *Portal) conflictsOf(name string) ([]recordscap.FolderConflicts, error) {
	project, err := p.recordsProject(name)
	if err != nil {
		return nil, err
	}
	st, err := p.opt.Records.State(project)
	return st.Conflicts, err
}

func (p *Portal) apiConflicts(w http.ResponseWriter, r *http.Request) {
	list, err := p.conflictsOf(r.PathValue("project"))
	answer(w, http.StatusOK, list, err)
}

// pickRecord keeps a record to win its conflict at the lead's next merge, audits it, and tells the lead.
func (p *Portal) pickRecord(r *http.Request, name, id string) error {
	project, err := p.recordsProject(name)
	if err != nil {
		return err
	}
	err = p.opt.Records.Pick(project, id, "owner:"+user(r.Context()), p.opt.Now())
	if err = p.record(r, gateway.AuditEntry{Project: project, Action: "record.pick", Target: id}, "refused", err); err != nil {
		return err
	}
	if lead, err := p.opt.Units.LeadOf(project); err == nil && lead != nil {
		p.srv.NotifySession(project, lead.Session, "the owner picked record "+id+" to win its conflict. Call reduce_records to apply it, then save.")
	}
	return nil
}

func (p *Portal) apiPick(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(w, r, "pick", &body); err != nil {
		apiError(w, err)
		return
	}
	answer(w, http.StatusNoContent, nil, p.pickRecord(r, r.PathValue("project"), body.ID))
}
