package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestASessionsServerAndSidecarsShareOnePrivateTmp(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		*c = sidecarConfig(t, testmcp.ModeSidecar)
		editKind(c, func(k *Kind) { k.SharedTmp = true })
		fake = withRunner(t, c)
	})

	sid := e.open()
	e.tool(sid, "whoami")

	tmp := filepath.Join(runner.SocketDir(e.srv.cfg.StateDir, sid), "tmp")
	for _, unit := range []string{runner.SessionUnit(sid), runner.SidecarUnit(sid, "my-engine")} {
		args := readFile(t, filepath.Join(fake, unit+".args"))
		for _, want := range []string{"--property=BindPaths=" + tmp + ":/tmp", "--property=BindPaths=" + tmp + ":/var/tmp"} {
			if !strings.Contains(args, want) {
				t.Errorf("%s has no %s", unit, want)
			}
		}
		if strings.Contains(args, "PrivateTmp=yes") {
			t.Errorf("%s still gets a /tmp of its own", unit)
		}
	}
	if fi, err := os.Stat(tmp); err != nil || fi.Mode()&(os.ModePerm|os.ModeSticky) != 0o770|os.ModeSticky {
		t.Errorf("the shared /tmp is not 1770 for the units' group: %v, %v", fi.Mode(), err)
	}
	if probe := readFile(t, filepath.Join(fake, "switchboard-probe-p.service.args")); !strings.Contains(probe, filepath.Join(runner.SocketDir(e.srv.cfg.StateDir, "probe-p"), "tmp")+":/tmp") {
		t.Errorf("the probe's server does not share /tmp with its sidecars: %s", probe)
	}

	e.do("DELETE", sid, "")
	waitFor(t, "the shared /tmp to go with the session", func() bool {
		_, err := os.Stat(tmp)
		return os.IsNotExist(err)
	})
}

func TestEachUnitKeepsItsOwnTmpWithoutSharedTmp(t *testing.T) {
	t.Parallel()
	var fake string
	e := newEnv(t, func(c *Config, _ *Options) {
		*c = sidecarConfig(t, testmcp.ModeSidecar)
		fake = withRunner(t, c)
	})

	sid := e.open()
	e.tool(sid, "whoami")

	if args := readFile(t, filepath.Join(fake, runner.SidecarUnit(sid, "my-engine")+".args")); !strings.Contains(args, "--property=PrivateTmp=yes") || strings.Contains(args, ":/tmp") {
		t.Errorf("a sidecar without sharedTmp: %s", args)
	}
}

func TestSharedTmpNeedsSidecarsAndTheRunner(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]string{
		`"runner":{"socket":"/r.sock"},"kinds":{"p":{"sharedTmp":true,"server":{"command":["/bin/x"]}}}`:                                       "needs sidecars",
		`"kinds":{"p":{"sharedTmp":true,"capabilities":["sidecars"],"server":{"command":["/bin/x"]},"sidecars":{"e":{"command":["/bin/e"]}}}}`: "needs the runner",
	} {
		if _, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s",` + body + `}`)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
}
