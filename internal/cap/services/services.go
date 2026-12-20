// Package services makes the state that the capabilities share, once for each gateway, and gives the capabilities'
// factories (docs/design.md, section 3). Main makes one Services and gives it to the gateway and to the portal, so
// every kind and the portal use the same managers and no capability keeps a global value.
package services

import (
	"log/slog"

	cachecap "github.com/Altirix/switchboard/internal/cap/cache"
	recordscap "github.com/Altirix/switchboard/internal/cap/records"
	relaycap "github.com/Altirix/switchboard/internal/cap/relay"
	sharedcap "github.com/Altirix/switchboard/internal/cap/shared"
	storecap "github.com/Altirix/switchboard/internal/cap/store"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/store"
)

// Services is the shared state of the capabilities of one gateway.
type Services struct {
	// Samples is the sample store.
	Samples *store.Store
	// Units keeps the units and the claims.
	Units *unitscap.Manager
	// Cache builds and finds the analysis caches of the samples.
	Cache *cachecap.Manager
	// Changes is the state of the shared capability, with its change requests.
	Changes *sharedcap.Book
	// Records is the state of the records reducer.
	Records *recordscap.Book
	// Relay keeps what the relay reports. The gateway takes it as Options.Relay.
	Relay *relaycap.Book
}

// New makes the services of a gateway config and its store. The sample store logs to log when it is not nil.
func New(cfg *gateway.Config, st *state.Store, log *slog.Logger) *Services {
	samples, relay := storecap.NewStore(cfg, log), relaycap.NewBook(st)
	units := unitscap.NewManager(cfg, st, samples, relay)
	return &Services{
		Samples: samples, Units: units, Cache: cachecap.NewManager(cfg, samples),
		Changes: sharedcap.NewBook(cfg, st, units), Records: recordscap.NewBook(cfg, st), Relay: relay,
	}
}

// Options gives the gateway options with the capabilities' factories and the relay's book.
func (s *Services) Options(opt gateway.Options) gateway.Options {
	opt.Capabilities, opt.Relay = s.Factories(), s.Relay
	return opt
}

// Factories gives the factory of each capability that this build knows, by name.
func (s *Services) Factories() map[string]gateway.Factory {
	return map[string]gateway.Factory{
		workspace.Name:  workspace.New,
		relaycap.Name:   relaycap.New(s.Relay),
		storecap.Name:   storecap.New(s.Samples),
		unitscap.Name:   unitscap.New(s.Units),
		sharedcap.Name:  sharedcap.New(s.Changes, s.Records),
		cachecap.Name:   cachecap.New(s.Cache),
		recordscap.Name: recordscap.New(s.Units, s.Records, s.Samples),
	}
}
