package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/names"
	"github.com/Altirix/switchboard/internal/units"
)

// This file is the data of the capabilities units, shared, cache and records in a kind.

// UnitsConfig is the data part of the units capability (docs/design.md, section 14d, rule 2).
type UnitsConfig struct {
	// Discover makes units from the files of the project's base branch.
	Discover []units.Rule `json:"discover,omitempty"`
	// Samples makes one unit for each sample. It needs the store capability.
	Samples *units.SampleRule `json:"samples,omitempty"`
	// Claims lists the tools whose arguments a claim must cover.
	Claims []ClaimRule `json:"claims,omitempty"`
	// ReadOnly lists the server's tools that change nothing. When it is set, a session must hold a unit to call a
	// tool that is in neither list, so a new tool fails closed.
	ReadOnly []string `json:"readOnly,omitempty"`
	// MaxPerSession is the most units that one session may hold. The default is 1.
	MaxPerSession int `json:"maxPerSession,omitempty"`
	// Submit is how unit_submit checks a unit before it is ready for review.
	Submit *SubmitConfig `json:"submit,omitempty"`
}

// SubmitConfig lists the checks of unit_submit.
type SubmitConfig struct {
	// Checks are tools of the session's server, such as an ERC or a DRC. A unit is ready only when each passes.
	Checks []SubmitCheck `json:"checks,omitempty"`
}

// SubmitCheck is one tool call of the server. The string values of Arguments may hold {unit} and {path}, the
// unit's first path.
type SubmitCheck struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ClaimRule names a tool argument that a claim must cover.
type ClaimRule struct {
	Tool string `json:"tool"`
	// Arg is the argument's name. A dot reaches into an object, such as "target.path".
	Arg string `json:"arg"`
	// Kind is "path" (a file in the work tree), "sample" (a sample's name or path), "unit" (a unit id) or "range"
	// (an address, which a unit's ranges cover).
	Kind string `json:"kind"`
}

// ClaimKinds are the kinds of a ClaimRule.
var ClaimKinds = []string{"path", "sample", "unit", "range"}

func (u *UnitsConfig) complete(hasStore bool) error {
	for _, r := range u.Discover {
		if err := r.Check(); err != nil {
			return err
		}
	}
	if u.Samples != nil && !hasStore {
		return errors.New("units.samples needs the store capability")
	}
	for _, c := range u.Claims {
		if c.Tool == "" || c.Arg == "" || !slices.Contains(ClaimKinds, c.Kind) {
			return fmt.Errorf("units.claims: %+v needs a tool, an arg, and a kind of path, sample, unit or range", c)
		}
	}
	if u.MaxPerSession <= 0 {
		u.MaxPerSession = 1
	}
	if u.Submit != nil {
		for _, c := range u.Submit.Checks {
			var args map[string]any
			if c.Tool == "" || (len(c.Arguments) > 0 && json.Unmarshal(c.Arguments, &args) != nil) {
				return fmt.Errorf("units.submit.checks: %s needs a tool, and arguments that are an object", c.Tool)
			}
		}
	}
	return nil
}

// SharedConfig is the data part of the shared capability.
type SharedConfig struct {
	// Units are patterns of path.Match on unit ids, such as "iface:*". A matching unit is shared state: its holder
	// owns it, and others ask for a change.
	Units []string `json:"units"`
	// Requires lists which units need which shared units. A unit that needs a shared unit goes stale when the
	// shared unit changes.
	Requires []Requirement `json:"requires,omitempty"`
	// Staleness is what a stale unit may not do (docs/design.md, section 9.3): "notice" (it may do all),
	// "submit" (the default: unit_submit refuses it) or "push" (also, the gate refuses its files).
	Staleness string `json:"staleness,omitempty"`
}

// The values of SharedConfig.Staleness.
const (
	StaleNotice = "notice"
	StaleSubmit = "submit"
	StalePush   = "push"
)

// CacheConfig is how a kind builds the cache of a sample.
type CacheConfig struct {
	// Command is the builder's absolute path, then its arguments. They may hold {sample} (the sample's path),
	// {out} (the folder to fill), {name} and {sha256}.
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
	// Profile names the way of analysis, such as the loader and base address. One sample has one entry for each
	// profile and version.
	Profile string `json:"profile,omitempty"`
	// Version names the builder's tool versions. A new version makes new entries.
	Version string `json:"version"`
	// Timeout ends a build that takes longer. The default is 30m.
	Timeout conf.Duration `json:"timeout,omitempty"`
	// MaxBytes is the largest entry. The default is 4 GiB.
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// OnUpload builds the cache of each sample when it is uploaded.
	OnUpload bool `json:"onUpload,omitempty"`
}

func (c *CacheConfig) complete() error {
	switch {
	case len(c.Command) == 0 || !filepath.IsAbs(c.Command[0]):
		return errors.New("cache.command must start with an absolute path")
	case strings.TrimSpace(c.Version) == "":
		return errors.New("cache.version is required: name the builder's tool versions")
	case c.Timeout < 0 || c.MaxBytes < 0:
		return errors.New("cache.timeout and cache.maxBytes must not be below zero")
	}
	if c.Profile == "" {
		c.Profile = "default"
	}
	if !names.Valid(c.Profile) {
		return fmt.Errorf("cache.profile %q: use 1 to 63 of a-z, 0-9 and -", c.Profile)
	}
	if c.Timeout == 0 {
		c.Timeout = conf.Duration(30 * time.Minute)
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 4 << 30
	}
	return nil
}

// RecordsConfig maps a server's tools to records (docs/design.md, section 14d).
type RecordsConfig struct {
	// Dir is the folder of the records in the work tree. The default is "notes/". Its last part may be {sample} or
	// {sha8}, such as "notes/{sha8}/": each sample then has a folder. That needs the store capability.
	Dir string `json:"dir,omitempty"`
	// Tools are the tools whose successful calls become records.
	Tools []RecordTool `json:"tools"`
	// Import is a tool of the server that loads a merged file. Before the first call of a session reaches the
	// server, the gateway calls it once for each merged file in the work tree.
	Import *ImportTool `json:"import,omitempty"`
}

// ImportTool is a call of the server. The string values of Arguments may hold {path}, the merged file's absolute
// path, and {dir}, its folder in the work tree.
type ImportTool struct {
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// The templates of RecordsConfig.Dir.
const (
	SampleTemplate = "{sample}"
	SHA8Template   = "{sha8}"
)

// RecordsBase is the part of a records folder before its template, or the whole folder when it has none.
func RecordsBase(dir string) (base string, templated bool) {
	for _, t := range []string{SampleTemplate, SHA8Template} {
		if b, ok := strings.CutSuffix(dir, t+"/"); ok {
			return b, true
		}
	}
	return dir, false
}

// RecordTool maps the arguments of one tool to a record. A dot in an argument's name reaches into an object.
type RecordTool struct {
	Tool string `json:"tool"`
	// Record is the record's kind, such as "name", "type" or "comment".
	Record string `json:"record"`
	// Addr names the argument with the address.
	Addr string `json:"addr"`
	// Value names the argument with the value.
	Value string `json:"value"`
	// Why names the argument with the reason, if the tool has one.
	Why string `json:"why,omitempty"`
}

func (r *RecordsConfig) complete(hasStore bool) error {
	if r.Dir == "" {
		r.Dir = "notes/"
	}
	base, templated := RecordsBase(r.Dir)
	clean := strings.HasSuffix(r.Dir, "/") && !strings.ContainsAny(base, "{}") && (base == "" || gate.ValidEntry(base))
	if !clean || (!templated && base == "") {
		return fmt.Errorf("records.dir %q must be a clean relative folder that ends in /, with {sample} or {sha8} only as its last part", r.Dir)
	}
	if templated && !hasStore {
		return fmt.Errorf("records.dir %q needs the store capability", r.Dir)
	}
	if i := r.Import; i != nil {
		var args map[string]any
		if i.Tool == "" || (len(i.Arguments) > 0 && json.Unmarshal(i.Arguments, &args) != nil) {
			return errors.New("records.import needs a tool, and arguments that are an object")
		}
	}
	if len(r.Tools) == 0 {
		return errors.New("records.tools is empty")
	}
	for _, t := range r.Tools {
		if t.Tool == "" || t.Addr == "" || t.Value == "" || !names.Valid(t.Record) {
			return fmt.Errorf("records.tools: %+v needs a tool, an addr, a value, and a record of a-z, 0-9 and -", t)
		}
	}
	return nil
}

// Requirement says that the units that match Unit need the shared units that match Needs.
type Requirement struct {
	Unit  string   `json:"unit"`
	Needs []string `json:"needs"`
}

// IsShared reports whether a unit id is shared state.
func (c *SharedConfig) IsShared(unit string) bool { return matchAny(c.Units, unit) }

// Needs reports whether unit needs the shared unit.
func (c *SharedConfig) Needs(unit, shared string) bool {
	if unit == shared || !c.IsShared(shared) {
		return false
	}
	return slices.ContainsFunc(c.Requires, func(r Requirement) bool { return matchAny([]string{r.Unit}, unit) && matchAny(r.Needs, shared) })
}

func matchAny(patterns []string, s string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		ok, _ := path.Match(p, s) // complete checks every pattern
		return ok
	})
}

func (c *SharedConfig) complete() error {
	if len(c.Units) == 0 {
		return errors.New("shared.units is empty: name the shared units")
	}
	if c.Staleness == "" {
		c.Staleness = StaleSubmit
	}
	if !slices.Contains([]string{StaleNotice, StaleSubmit, StalePush}, c.Staleness) {
		return fmt.Errorf("shared.staleness %q: use notice, submit or push", c.Staleness)
	}
	patterns := slices.Clone(c.Units)
	for _, r := range c.Requires {
		if r.Unit == "" || len(r.Needs) == 0 {
			return fmt.Errorf("shared.requires: %+v needs a unit and the shared units it needs", r)
		}
		patterns = append(append(patterns, r.Unit), r.Needs...)
	}
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("shared: pattern %q: %w", p, err)
		}
	}
	return nil
}
