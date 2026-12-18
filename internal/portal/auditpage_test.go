package portal

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
)

// auditEnv is a portal whose audit holds two entries that went through and one that was refused.
func auditEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "drain", Result: "ok"})
	e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "project.create", Target: "kept-out", Result: "ok"})
	e.srv.Audit(gateway.AuditEntry{Actor: "cloud", Action: "claim", Target: "fw.bin", Result: "refused", Detail: "held by codex"})
	return e
}

func TestTheRefusedOnlyChipKeepsTheRefusedEntries(t *testing.T) {
	t.Parallel()
	for name, query := range map[string]string{"the chip turns it on": "?toggle=refused", "the filter keeps it on": "?refused=1"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Arrange
			e := auditEnv(t)

			// Act
			body := e.get("/local/audit"+query, http.StatusOK)

			// Assert
			contains(t, body, `aria-pressed="true">Refused only</button>`, `<input type="hidden" name="refused" value="1">`, "fw.bin")
			if strings.Contains(body, "kept-out") {
				t.Error("the refused filter keeps an entry that went through")
			}
		})
	}
}

func TestTheChipTurnsTheRefusedFilterOff(t *testing.T) {
	t.Parallel()
	// Arrange
	e := auditEnv(t)

	// Act
	body := e.get("/local/audit?refused=1&toggle=refused", http.StatusOK)

	// Assert
	contains(t, body, `aria-pressed="false">Refused only</button>`, "kept-out", "fw.bin")
}

func TestTheEventsHeadCountsTheEntriesThatTheFiltersKeep(t *testing.T) {
	t.Parallel()
	// Arrange
	e := auditEnv(t)

	// Act
	all := e.get("/local/audit", http.StatusOK)
	refused := e.get("/local/audit?refused=1", http.StatusOK)

	// Assert
	contains(t, refused, `Events <span class="count tone-neutral">1</span>`)
	if !strings.Contains(all, `Events <span class="count tone-neutral">`) || strings.Contains(all, `tone-neutral">1</span>`) {
		t.Error("the head of all entries does not count them all")
	}
}

func TestTheAuditPageShowsTheNewestTwoHundredEntries(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)
	for range 201 {
		e.srv.Audit(gateway.AuditEntry{Actor: "owner", Action: "x.y", Result: "ok"})
	}

	// Act
	body := e.get("/local/audit?action=x.y", http.StatusOK)

	// Assert
	contains(t, body, `Events <span class="count tone-neutral">201</span>`)
	if got := strings.Count(body, `<td data-label="Action" class="mono">x.y</td>`); got != 200 {
		t.Errorf("the page shows %d entries, want 200", got)
	}
}

func TestTheAPIKeepsOnlyRefusedEntriesWithRefused(t *testing.T) {
	t.Parallel()
	// Arrange
	e := auditEnv(t)

	// Act
	body := e.get("/api/v1/audit?refused=1", http.StatusOK)

	// Assert
	if strings.Count(body, `"action"`) != 1 || !strings.Contains(body, "fw.bin") {
		t.Errorf("refused entries = %s", body)
	}
}
