package portal

import (
	"errors"
	"net/http"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the limits of each kind's units, which the owner sets below the cap that Nix sets (docs/portal.md,
// flow PF14).

// LimitsChange is the body of a change of a kind's limits, as systemd writes them, such as "1G" and "256". An empty
// field takes the cap.
type LimitsChange struct {
	MemoryMax string `json:"memoryMax"`
	TasksMax  string `json:"tasksMax"`
}

func (p *Portal) limitRoutes(m *http.ServeMux, h string) {
	m.HandleFunc("PUT /api/v1/kinds/{kind}/limits", p.apiLimits)
	m.HandleFunc("POST "+h+"/kinds/{kind}/limits", p.limitsForm)
}

// setLimits checks and sets the limits of a kind, and audits the change.
func (p *Portal) setLimits(r *http.Request, kind string, c LimitsChange) (gateway.KindLimits, error) {
	l, err := runner.ParseLimits(c.MemoryMax, c.TasksMax)
	var set gateway.KindLimits
	if err == nil {
		set, err = p.srv.SetKindLimits(kind, l)
	}
	if err != nil && !errors.Is(err, gateway.ErrNoKind) && !errors.Is(err, gateway.ErrNoRunner) {
		err = badRequest("%s", err.Error())
	}
	if errors.Is(err, gateway.ErrNoKind) {
		return set, err
	}
	return set, p.record(r, gateway.AuditEntry{Action: "kind.limits", Target: kind, Detail: set.Applied().String()}, "refused", err)
}

func (p *Portal) apiLimits(w http.ResponseWriter, r *http.Request) {
	var c LimitsChange
	err := decodeJSON(w, r, "limits", &c)
	var set gateway.KindLimits
	if err == nil {
		set, err = p.setLimits(r, r.PathValue("kind"), c)
	}
	answer(w, http.StatusOK, set, err)
}

func (p *Portal) limitsForm(w http.ResponseWriter, r *http.Request) {
	c := LimitsChange{MemoryMax: r.PostFormValue("memoryMax"), TasksMax: r.PostFormValue("tasksMax")}
	_, err := p.setLimits(r, r.PathValue("kind"), c)
	switch {
	case errors.Is(err, gateway.ErrNoKind):
		p.render(w, r, http.StatusNotFound, "notfound", "Not found", "kinds", "That kind does not exist.")
	case err != nil:
		p.redirect(w, r, p.link("/kinds"), "limits-refused")
	default:
		p.redirect(w, r, p.link("/kinds"), "limits-saved")
	}
}
