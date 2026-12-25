// Package cache is the cache capability (docs/design.md, section 10.4). A builder, such as a headless analysis, runs
// once for each sample, profile and tool version. Its output becomes a read-only entry that every session of the
// project can read, so no session repeats the work.
//
// An entry is <project>/cache/<sha256>/<profile>-<version hash>/, with a manifest.json of its files. A build writes
// to <project>/cache/.build/<id>/out, then the gateway checks it and renames it into place. With the runner, the
// build runs in a unit of its own, with the sample read only and no network.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Altirix/switchboard/internal/build"
	"github.com/Altirix/switchboard/internal/cap/kit"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

// Name is the capability's name.
const Name = "cache"

// Capability is the cache capability of one kind.
type Capability struct {
	m *Manager
	// run runs the builds on the runner, or is nil.
	run gateway.BuildRunner
}

// New gives the capability's factory. Every kind shares the manager m.
func New(m *Manager) gateway.Factory {
	return func(env gateway.CapabilityEnv) (gateway.Capability, error) {
		if env.Kind.Cache == nil {
			return nil, errors.New("the cache capability needs cache.command and cache.version")
		}
		return &Capability{m: m, run: env.Builds}, nil
	}
}

// Name gives the capability's name.
func (*Capability) Name() string { return Name }

// Tools gives cache_lookup and cache_build.
func (c *Capability) Tools() []gateway.Tool {
	return []gateway.Tool{
		{
			Definition: json.RawMessage(`{"name":"cache_lookup","description":"Find the analysis cache of a sample. When it is ready, read its files at the path given: they are read only. When it is building, you may wait or start your own analysis.","inputSchema":{"type":"object","properties":{"sample":{"type":"string","description":"The sample's name from samples_list."}},"required":["sample"]}}`),
			Call:       c.lookup,
		},
		{
			Definition: json.RawMessage(`{"name":"cache_build","description":"Start the build of a sample's analysis cache, when it has none or its last build failed. Call cache_lookup to see its state.","inputSchema":{"type":"object","properties":{"sample":{"type":"string"}},"required":["sample"]}}`),
			Call:       c.build,
		},
	}
}

func sampleArg(raw json.RawMessage) (string, error) {
	a, err := kit.Args[struct {
		Sample string `json:"sample"`
	}](raw)
	switch {
	case err != nil:
		return "", err
	case a.Sample == "":
		return "", errors.New("sample is empty: call samples_list for the names")
	case !store.ValidName(a.Sample):
		return "", errors.New("sample is not a sample name: call samples_list for the names")
	}
	return a.Sample, nil
}

func (c *Capability) lookup(_ context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	name, err := sampleArg(raw)
	if err != nil {
		return "", err
	}
	e, err := c.m.Entry(s.Project(), name)
	if err != nil {
		return "", notFound(err, name)
	}
	b, err := json.Marshal(e)
	return string(b), err
}

func (c *Capability) build(_ context.Context, s *gateway.Session, raw json.RawMessage) (string, error) {
	name, err := sampleArg(raw)
	if err != nil {
		return "", err
	}
	e, err := c.m.Build(s.Project(), name, c.run)
	if err != nil {
		return "", notFound(err, name)
	}
	if e.State == build.StateReady {
		return "The cache of " + name + " is ready at " + e.Path + ".", nil
	}
	return "The cache of " + name + " is building. Call cache_lookup later.", nil
}

func notFound(err error, name string) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there is no sample %s: call samples_list", name)
	}
	return err
}
