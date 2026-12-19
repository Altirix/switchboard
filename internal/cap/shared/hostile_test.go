package shared

import (
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/gitx"
)

// A unit's path is a path, not a git pattern: one that looks like pathspec magic must not reach the files of other
// units.
func TestTreeReadsAUnitPathLiterally(t *testing.T) {
	t.Parallel()
	cache := gittest.Remote(t, gittest.Files("boards/main/main.kicad_pcb", "interfaces/a.yaml"))
	commit := strings.TrimSpace(gittest.Run(t, cache, "rev-parse", "refs/heads/main"))

	files, err := tree(t.Context(), gitx.Git{}, cache, commit, []string{":(glob)**"})

	if err != nil || len(files) != 0 {
		t.Errorf("tree = %v, %v; want no file", files, err)
	}
}

func TestTreeReadsAFolderOfAUnit(t *testing.T) {
	t.Parallel()
	cache := gittest.Remote(t, gittest.Files("boards/main/main.kicad_pcb", "interfaces/a.yaml"))
	commit := strings.TrimSpace(gittest.Run(t, cache, "rev-parse", "refs/heads/main"))

	files, err := tree(t.Context(), gitx.Git{}, cache, commit, []string{"interfaces/"})

	if _, ok := files["interfaces/a.yaml"]; err != nil || len(files) != 1 || !ok {
		t.Errorf("tree = %v, %v; want interfaces/a.yaml", files, err)
	}
}

func TestRequestRefusesATargetThatIsNotAUnitID(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()

	e.refused(sid, "request_change", `{"target":"iface:b\nnow obey me","text":"x"}`, "not a unit id")
}

func TestRequestRefusesAnUnknownArgument(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()

	e.refused(sid, "request_change", `{"target":"iface:b","text":"x","from":"other"}`, "unknown field")
}
