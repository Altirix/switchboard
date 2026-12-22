package portal

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
)

// jackKeys gives the state of each jack, in order. A free jack is "".
func jackKeys(jacks []jack) []string {
	keys := make([]string, 0, len(jacks))
	for _, j := range jacks {
		keys = append(keys, j.Key)
	}
	return keys
}

// boardHost is a host row with the sessions of the states. Their last use is ahead of now, so that a slow run of the tests
// does not make them idle.
func boardHost(now time.Time, live, maxLive int, states ...gateway.State) hostRow {
	h := hostRow{Name: "rea", Known: true, Info: HostInfo{Live: live, Max: maxLive}}
	for _, st := range states {
		h.Info.Sessions = append(h.Info.Sessions, HostSession{SessionInfo: gateway.SessionInfo{
			Session: "S1", Project: "fw", Client: "codex", State: st, LastActive: now.Add(time.Hour),
		}})
	}
	return h
}

func TestHostJacks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := e.portal.opt.Now()
	cases := map[string]struct {
		host hostRow
		want []string
	}{
		"a parked session takes no place of a live one": {
			boardHost(now, 1, 3, gateway.StateParked, gateway.StateBound), []string{"parked", "active", "", ""},
		},
		"an ending session holds its place": {
			boardHost(now, 2, 2, gateway.StateBound, gateway.StateEnding), []string{"active", "ending"},
		},
		"an older gateway gives only the number": {boardHost(now, 2, 3), []string{"active", "active", ""}},
		"a host that never answered":             {hostRow{Name: "rea"}, []string{}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := jackKeys(e.portal.hostJacks(c.host).Jacks); !slices.Equal(got, c.want) {
				t.Errorf("got jacks %q, want %q", got, c.want)
			}
		})
	}
}

func TestAJackSaysItsSessionAndOpensIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := e.portal.opt.Now()

	got := e.portal.hostJacks(boardHost(now, 0, 0, gateway.StateParked)).Jacks

	want := jack{Key: "parked", Label: "fw, codex: Parked", Link: "/rea/sessions/S1"}
	if len(got) != 1 || got[0] != want || got[0].Mark() != "!" {
		t.Errorf("got %+v, want %+v with the mark !", got, want)
	}
}

// The numbers come from the host, so a very large one must not make a jack for each place.
func TestABayLeavesOutTheJacksThatItHasNoRoomFor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cases := map[string]struct{ live, places, more int }{
		"all fit":                     {1, boardJacks, 0},
		"one free place too many":     {1, boardJacks + 1, 1},
		"live and free ones too many": {boardJacks + 2, boardJacks + 5, 5},
		"more than memory can hold":   {1, math.MaxInt, math.MaxInt - boardJacks},
	}
	for name, c := range cases {
		row := e.portal.hostJacks(boardHost(e.portal.opt.Now(), c.live, c.places, gateway.StateBound))
		if len(row.Jacks) != boardJacks || row.More != c.more {
			t.Errorf("%s: the bay shows %d and leaves out %d, want %d and %d", name, len(row.Jacks), row.More, boardJacks, c.more)
		}
	}
}

func TestOverviewShowsAJackForEachSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sid := e.mcp.Open("app", "")

	hosts := sectionOf(t, e.get("/", http.StatusOK), "hosts-h")

	contains(t, hosts, `<a class="jack starting" href="/local/sessions/`+sid+`"`)
	// The kinds browser (3) and notes (3) and the project (2) leave seven free. The legend has one more.
	if got := strings.Count(hosts, `<span class="jack" aria-hidden="true">`); got != 8 {
		t.Errorf("got %d free jacks with the legend's, want 8", got)
	}
}

func TestOverviewShowsAJackForEachEndpoint(t *testing.T) {
	t.Parallel()
	e := endpointsOf(t, sample(`"target":"fetch"`, "1")+","+sample(`"target":"docs"`, "0"))

	hosts := sectionOf(t, e.get("/", http.StatusOK), "hosts-h")

	contains(t, hosts, ">1 of 2 up", `<a class="jack up" href="/endpoints" title="fetch: Up">`, `<a class="jack down" href="/endpoints?state=down" title="docs: Down">`)
}

func TestOverviewHasNoEndpointsBayWithoutEndpoints(t *testing.T) {
	t.Parallel()
	for name, e := range map[string]*env{"no metrics store": newEnv(t), "no probe result": endpointsOf(t, "")} {
		if strings.Contains(sectionOf(t, e.get("/", http.StatusOK), "hosts-h"), "From the metrics store") {
			t.Errorf("%s: the board has a bay for the endpoints", name)
		}
	}
}
