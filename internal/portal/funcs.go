package portal

import (
	"errors"
	"fmt"
	"html/template"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/runner"
)

// stateMark is how a session's state shows: a word and a mark, never colour alone (docs/portal.md, PD08).
type stateMark struct {
	Key, Word, Mark, Tone string
}

// activeFor is how long after its last call a session shows as active (docs/portal.md, section 6b).
const activeFor = 60 * time.Second

func uiState(s gateway.SessionInfo, now time.Time) stateMark {
	switch s.State {
	case gateway.StateNew:
		return stateMark{"starting", "Starting", "○", "neutral"}
	case gateway.StateBound:
		if now.Sub(s.LastActive) < activeFor {
			return stateMark{"active", "Active", "●", "ok"}
		}
		return stateMark{"idle", "Idle", "◐", "neutral"}
	case gateway.StateBroken:
		return stateMark{"broken", "Broken", "✖", "danger"}
	case gateway.StateEnding:
		return stateMark{"ending", "Ending", "◌", "neutral"}
	case gateway.StateParked:
		return stateMark{"parked", "Parked", "⚠", "warn"}
	case gateway.StateEnded:
		return stateMark{"ended", "Ended", "", "neutral"}
	}
	return stateMark{string(s.State), string(s.State), "", "neutral"}
}

// ago is a time relative to now, such as "4 min ago" (docs/portal.md, PD13).
func ago(t, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := now.Sub(t)
	switch {
	case d < 45*time.Second:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", max(1, int(d.Round(time.Minute)/time.Minute)))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days ago", int(d/(24*time.Hour)))
}

// size is a byte count in KiB, MiB or GiB with one decimal (docs/portal.md, section 10).
func size(n int64) string {
	const k = 1024
	switch {
	case n < k:
		return fmt.Sprintf("%d B", n)
	case n < k*k:
		return fmt.Sprintf("%.1f KiB", float64(n)/k)
	case n < k*k*k:
		return fmt.Sprintf("%.1f MiB", float64(n)/(k*k))
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(k*k*k))
}

// group writes a count with digit groups, such as 18,420.
func group(n int64) string {
	s := strconv.FormatInt(n, 10)
	if n < 0 {
		return "-" + group(-n)
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// short is a hash as "3f9a…c21e".
func short(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:4] + "…" + h[len(h)-4:]
}

// head is at most the first n bytes of id. A peer sends the session ids of its views, so one may be shorter than n.
func head(id string, n int) string {
	return id[:min(n, len(id))]
}

func dict(kv ...any) (map[string]any, error) {
	if len(kv)%2 != 0 {
		return nil, errors.New("dict needs pairs")
	}
	m := map[string]any{}
	for pair := range slices.Chunk(kv, 2) {
		k, ok := pair[0].(string)
		if !ok {
			return nil, errors.New("dict keys are strings")
		}
		m[k] = pair[1]
	}
	return m, nil
}

// percent is used against limit, from 0 to 100, for a meter.
func percent(used, limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return min(100, used*100/limit)
}

// plural is a count and its word, with an s when the count is not one: "1 host", "3 hosts".
func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

var funcs = template.FuncMap{
	"state":   uiState,
	"ago":     ago,
	"size":    size,
	"group":   group,
	"short":   short,
	"head":    head,
	"dict":    dict,
	"percent": percent,
	"icon":    icon,
	"cores":   cores,
	"join":    strings.Join,
	"clock":   func(t time.Time) string { return t.Local().Format("15:04:05") },
	"when":    func(t time.Time) string { return t.Local().Format("2 Jan 2006 15:04") },
	"day":     func(t time.Time) string { return t.Local().Format("2 Jan") },
	"iso":     func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"dur":     func(d time.Duration) string { return fmt.Sprintf("%.1f s", d.Seconds()) },
	"left": func(s gateway.SessionInfo, now time.Time) string {
		timeout, err := time.ParseDuration(s.IdleTimeout)
		if err != nil {
			return "-"
		}
		d := max(0, (timeout - now.Sub(s.LastActive)).Round(time.Second))
		return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
	},
	"int64":  func(n int) int64 { return int64(n) },
	"plural": plural,
	// bytes writes a size as a form takes it back, such as 2G, or "" for none.
	"bytes": func(n int64) string { return runner.Limits{MemoryMax: n}.MemoryText() },
}
