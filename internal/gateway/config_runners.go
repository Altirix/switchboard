package gateway

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/Altirix/switchboard/internal/remote"
)

// This file is the remote runners part of the config (docs/design.md, section 6.6).

// RunnersConfig is where remote runners connect to the gateway, and which kinds each one runs.
type RunnersConfig struct {
	// Listen is the address that remote runners dial, such as "0.0.0.0:8403".
	Listen string `json:"listen"`
	// CertFile and KeyFile are the listener's TLS certificate and key, in PEM. They are required, unless Insecure.
	CertFile string `json:"certFile,omitempty"`
	KeyFile  string `json:"keyFile,omitempty"`
	// Insecure listens with plain TCP. It is for tests only: the tokens go in clear.
	Insecure bool `json:"insecure,omitempty"`
	// Remote are the remote runners, by name.
	Remote map[string]RemoteRunner `json:"remote"`
}

// RemoteRunner is one remote runner, as the gateway knows it.
type RemoteRunner struct {
	// TokenFile holds the runner's token. The runner has the same token in a file of its own.
	TokenFile string `json:"tokenFile"`
	// Kinds are the kinds that the runner runs. Each one is a kind of the config, and runs on no other runner.
	Kinds []string `json:"kinds"`
}

// remoteCapabilities are the capabilities that a kind on a remote runner may have. The others need the gateway's
// folders: a git work tree, samples or the cache.
var remoteCapabilities = []string{"workspace", "sidecars", "view"}

// complete checks the runners, and gives the runner of each remote kind.
func (r *RunnersConfig) complete(kinds map[string]Kind) (map[string]string, error) {
	switch {
	case r.Listen == "":
		return nil, errors.New("runners: listen is required")
	case !r.Insecure && (!filepath.IsAbs(r.CertFile) || !filepath.IsAbs(r.KeyFile)):
		return nil, errors.New("runners: an absolute certFile and keyFile are required, unless insecure")
	case r.Insecure && (r.CertFile != "" || r.KeyFile != ""):
		return nil, errors.New("runners: insecure has no certificate: remove certFile and keyFile")
	case len(r.Remote) == 0:
		return nil, errors.New("runners: no remote runner")
	}
	of := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(r.Remote)) {
		rr := r.Remote[name]
		switch {
		case !remote.ValidName(name) || name == LocalRunner:
			return nil, fmt.Errorf("runners: name %q: use 1 to 63 of a-z, 0-9 and -, but not %s", name, LocalRunner)
		case !filepath.IsAbs(rr.TokenFile):
			return nil, fmt.Errorf("runners: %s: tokenFile must be an absolute path", name)
		case len(rr.Kinds) == 0:
			return nil, fmt.Errorf("runners: %s: no kinds", name)
		}
		for _, k := range rr.Kinds {
			if _, ok := kinds[k]; !ok {
				return nil, fmt.Errorf("runners: %s: kind %q is not in the config", name, k)
			}
			if other, dup := of[k]; dup {
				return nil, fmt.Errorf("runners: kind %s is on two runners, %s and %s: a kind runs on one runner", k, other, name)
			}
			of[k] = name
		}
	}
	return of, nil
}

// checkRemote refuses what a kind on a remote runner cannot have in this version. The runner's own config holds the
// command, the sidecars and sharedTmp.
func (k *Kind) checkRemote() error {
	switch {
	case len(k.Server.Command) > 0 || len(k.Server.Env) > 0:
		return fmt.Errorf("server is set, but the kind runs on runner %s: its config holds the command", k.runner)
	case len(k.Sidecars) > 0 || k.SharedTmp:
		return fmt.Errorf("sidecars or sharedTmp is set, but the kind runs on runner %s: its config holds them", k.runner)
	case k.Workspace == "git":
		return errors.New("workspace git cannot run on a remote runner in this version")
	}
	for _, c := range k.Capabilities {
		if !slices.Contains(remoteCapabilities, c) {
			return fmt.Errorf("capability %s cannot run on a remote runner in this version: it needs the gateway's folders", c)
		}
	}
	return nil
}

// checkOffer refuses a runner's offer of a kind that does not match the kind's config. The gateway checks it when the
// runner connects.
func (k *Kind) checkOffer(name string, offers map[string]remote.Offer) error {
	o, ok := offers[name]
	switch {
	case !ok:
		return fmt.Errorf("kind %s is not in the runner's config", name)
	case k.Has("sidecars") != (len(o.Sidecars) > 0):
		return fmt.Errorf("kind %s: the sidecars capability and the runner's sidecars do not match", name)
	case k.View != nil && k.View.Sidecar != "" && !slices.Contains(o.Sidecars, k.View.Sidecar):
		return fmt.Errorf("kind %s: view.sidecar %s is not a sidecar of the runner's kind", name, k.View.Sidecar)
	}
	for _, ep := range o.Endpoints {
		if _, ok := k.Endpoints[ep]; !ok {
			return fmt.Errorf("kind %s: the runner has a server for endpoint %q, which the kind does not have", name, ep)
		}
	}
	for _, ep := range slices.Sorted(maps.Keys(k.Endpoints)) {
		if k.Endpoints[ep].Tools == nil && !slices.Contains(o.Endpoints, ep) {
			return fmt.Errorf("kind %s: endpoint %s has no tools here and no server on the runner", name, ep)
		}
	}
	return nil
}
