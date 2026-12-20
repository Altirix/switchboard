// Package store is the store capability: a kind's sessions read the project's samples (docs/design.md, section 10).
// The owner uploads them in the portal. Agents get samples_list and a read-only folder, and the gate refuses a push
// that holds a sample (section 13.4).
package store

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

// Name is the capability's name.
const Name = "store"

// Capability serves the project's samples.
type Capability struct {
	store *store.Store
}

// New gives the capability's factory. Every kind shares the sample store s.
func New(s *store.Store) gateway.Factory {
	return func(gateway.CapabilityEnv) (gateway.Capability, error) { return &Capability{store: s}, nil }
}

// NewStore makes the sample store of a gateway config, with its limits, logging to log when it is not nil. Main makes
// one for the whole gateway.
func NewStore(cfg *gateway.Config, log *slog.Logger) *store.Store {
	s := store.New(cfg.StateDir)
	s.Log = cmp.Or(log, s.Log)
	if cfg.Samples.MaxFile > 0 {
		s.MaxFile = cfg.Samples.MaxFile
	}
	if cfg.Samples.Quota > 0 {
		s.Quota = cfg.Samples.Quota
	}
	return s
}

// Name gives the capability's name.
func (*Capability) Name() string { return Name }

// Tools gives samples_list.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{{
		Definition: json.RawMessage(`{"name":"samples_list","description":"List the project's samples: name, size, sha256, tags, notes and the read-only path of each. The same files are in the folder named by SWITCHBOARD_SAMPLES. Only the owner adds or removes samples. Never commit a sample: the push is refused.","inputSchema":{"type":"object","properties":{"tag":{"type":"string","description":"Only samples with this tag."}}}}`),
		Call:       c.list,
	}}
}

func (c *Capability) list(_ context.Context, s *gateway.Session, args json.RawMessage) (string, error) {
	r, err := kit.Args[struct {
		Tag string `json:"tag"`
	}](args)
	if err != nil {
		return "", err
	}
	list, err := c.store.List(s.Project().Name)
	if err != nil {
		return "", err
	}
	out := make([]store.Sample, 0, len(list))
	for _, x := range list {
		if r.Tag == "" || slices.ContainsFunc(x.Tags, func(t string) bool { return strings.EqualFold(t, r.Tag) }) {
			x.UploadedBy = ""
			out = append(out, x)
		}
	}
	b, err := json.Marshal(map[string]any{"samples": out})
	return string(b), err
}

// Policy adds the sha256 of each sample to the gate policy.
func (c *Capability) Policy(_ context.Context, p gateway.Project, _ string, pol *gate.Policy) error {
	h, err := c.store.Hashes(p.Name)
	if err != nil {
		return err
	}
	pol.SampleHashes = h
	return nil
}

// Status gives the sample count.
func (c *Capability) Status(s *gateway.Session) any {
	list, err := c.store.List(s.Project().Name)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"samples": len(list), "folder": c.store.Dir(s.Project().Name)}
}
