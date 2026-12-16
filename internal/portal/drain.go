package portal

import (
	"net/http"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the drain before a host reset (docs/portal.md, flow 7d).

// drainView is what the drain page and the drain API show.
type drainView struct {
	gateway.DrainStatus
	// Sessions are the live and parked sessions of every project.
	Sessions []gateway.SessionInfo `json:"sessions"`
	// Safe is true when the gateway drains and no session is live or parked: the host can reset.
	Safe bool `json:"safe"`
}

func (p *Portal) drainView() drainView {
	st := p.srv.Drained()
	return drainView{DrainStatus: st, Sessions: p.srv.Sessions(""), Safe: st.Safe()}
}

// drain starts or stops a drain, and audits it.
func (p *Portal) drain(r *http.Request, on bool) {
	if on {
		p.srv.Drain()
		p.audit(r, gateway.AuditEntry{Action: "drain", Target: p.cfg.Host})
		return
	}
	p.srv.Resume()
	p.audit(r, gateway.AuditEntry{Action: "drain.resume", Target: p.cfg.Host})
}

func (p *Portal) apiDrainStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, p.drainView())
}

func (p *Portal) apiDrain(w http.ResponseWriter, r *http.Request) {
	p.drain(r, true)
	writeJSON(w, http.StatusAccepted, p.drainView())
}

func (p *Portal) apiResume(w http.ResponseWriter, r *http.Request) {
	p.drain(r, false)
	writeJSON(w, http.StatusOK, p.drainView())
}

func (p *Portal) drainPage(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, http.StatusOK, "drain", "Drain", "projects", p.drainView())
}

// drainForm starts a drain when the owner typed the host name, or resumes.
func (p *Portal) drainForm(w http.ResponseWriter, r *http.Request) {
	back := "/" + p.cfg.Host + "/drain"
	if r.PostFormValue("action") == "resume" {
		p.drain(r, false)
		p.redirect(w, r, back, "resumed")
		return
	}
	if r.PostFormValue("confirm") != p.cfg.Host {
		p.redirect(w, r, back, "name-mismatch")
		return
	}
	p.drain(r, true)
	p.redirect(w, r, back, "draining")
}
