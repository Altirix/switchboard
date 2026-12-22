package remote

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file stops the units of an earlier run. A runner that the kernel kills cannot stop its units, and they live on
// in systemd. They would write in the folders of the next sessions, and keep the unit names.

// unitDescription is the description of each unit of the runner. It tells its units from those of another runner on
// the same host, which are in the same slice.
func (a *Agent) unitDescription() string { return "Switchboard unit of runner " + a.cfg.Name }

// stopLeftovers stops each unit that an earlier run of this runner left. When that run died during a bind, the slice
// is still frozen: every unit would stand still. Only a shared runner makes binds.
func (a *Agent) stopLeftovers() error {
	var errs []error
	if a.cfg.Shared {
		errs = append(errs, runner.ThawSlice(a.cfg.Systemctl))
	}
	units, err := a.leftovers()
	errs = append(errs, err)
	for _, u := range units {
		a.log.Warn("stopping a unit that an earlier run of the runner left", "unit", u)
		// systemd refuses to stop a frozen unit. The kill needs no thaw, but the stop, which waits for the end, does.
		// A unit that ended meanwhile fails the first two.
		_ = runner.Systemctl(a.cfg.Systemctl, "kill", "--signal=SIGKILL", "--", u)
		_ = runner.Systemctl(a.cfg.Systemctl, "thaw", "--", u)
		errs = append(errs, runner.Systemctl(a.cfg.Systemctl, "stop", "--", u))
	}
	return errors.Join(errs...)
}

// leftovers gives the units that systemd runs for this runner. The runner calls it before it starts one.
func (a *Agent) leftovers() ([]string, error) {
	// The runner's own arguments. It returns at once.
	out, err := guard.Detached(os.Environ(), a.cfg.Systemctl, "show", "--property=Id,Slice,Description", "--", "switchboard-*.service").Output()
	if err != nil {
		return nil, fmt.Errorf("the units of an earlier run: %w", err)
	}
	var units []string
	// systemctl gives the properties of each unit as lines, with an empty line between two units.
	for block := range strings.SplitSeq(string(out), "\n\n") {
		props := map[string]string{}
		for line := range strings.Lines(block) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			props[k] = v
		}
		if props["Slice"] == runner.Slice && props["Description"] == a.unitDescription() {
			units = append(units, props["Id"])
		}
	}
	return units, nil
}
