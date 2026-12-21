// Package authz is the scopes of the hub (docs/design.md, section 12.3): their keys, the rule that each scope keeps,
// and the edge's check of a key. It renders no page and records no audit: the portal shows and changes scopes
// through it, and each gateway checks again that a scope holds its project.
package authz

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/names"
	"github.com/Altirix/switchboard/internal/state"
)

// Project is what the rule needs of a project.
type Project struct {
	Kind string
	// Pushes is true when the project's kind pushes to git through the relay. Data is true when its kind holds the
	// owner's private data.
	Pushes, Data bool
	// Web is true when the project's kind reads the web, as a web profile does.
	Web bool
	// Undeclared is true for a project of a peer whose kind the hub's config does not describe. The rule then knows
	// none of the other fields, and keeps the project apart from all that the rule is about.
	Undeclared bool
}

// Facts is what the hub knows of one host.
type Facts struct {
	// Known is false for a host that the hub has not read yet, or does not have.
	Known    bool
	Projects map[string]Project
	// Prefix is the path of the host's MCP addresses at the edge, such as /lab, without a / at the end.
	Prefix string
}

// Hosts tells authz what the hub knows of each host.
type Hosts interface {
	// Self is the name of the hub. Its own config wins over what a peer reports.
	Self() string
	// Peers are the names of the other hosts.
	Peers() []string
	// Facts gives what the hub knows of a host now.
	Facts(host string) Facts
}

// Config is what authz takes from the hub.
type Config struct {
	Hosts    Hosts
	Profiles map[string]gateway.Profile
	// KeyHeader is the request header of the key at the check. The default is Authorization.
	KeyHeader string
	// Identity, when not nil, lets the check take a user that the edge verified (check.go).
	Identity *Identity
	Now      func() time.Time
}

// Identity is how the edge tells the check which user signed in.
type Identity struct {
	// Token is the secret that the edge sends in X-Switchboard-Identity.
	Token []byte
	// Scope is the OAuth scope that a token must hold, such as "sb".
	Scope string
}

// Info is a scope as the API and the pages show it. It never holds the key or its hash.
type Info struct {
	Name      string    `json:"name"`
	Members   []Member  `json:"members"`
	Profiles  []string  `json:"profiles"`
	Users     []string  `json:"users"`
	OAuthOnly bool      `json:"oauthOnly"`
	Own       bool      `json:"own"`
	Created   time.Time `json:"created"`
	LastUsed  time.Time `json:"lastUsed,omitzero"`
	// Granted are the profiles that the edge's check opens now. Problem says why it opens fewer than Profiles.
	Granted []string `json:"granted"`
	Problem string   `json:"problem,omitempty"`
}

// Issued is a scope with its new key. The hub gives the key once and does not keep it.
type Issued struct {
	Scope Info   `json:"scope"`
	Key   string `json:"key"`
}

// Authz is the scopes of the hub.
type Authz struct {
	cfg   Config
	book  *book
	paths map[string][]*regexp.Regexp
	fails failLimiter
}

// Open reads the scopes from the store. The first start of this version moves scopes.json of stateDir in.
func Open(ctx context.Context, st *state.Store, stateDir string, cfg Config) (*Authz, error) {
	b, err := load(ctx, st, stateDir)
	if err != nil {
		return nil, err
	}
	cfg.KeyHeader = cmp.Or(cfg.KeyHeader, "Authorization")
	return &Authz{cfg: cfg, book: b, paths: compileProfiles(cfg.Profiles)}, nil
}

// KeyHeader is the request header of the key at the check.
func (a *Authz) KeyHeader() string { return a.cfg.KeyHeader }

// Info gives a scope as the API shows it.
func (a *Authz) Info(sc Scope) Info {
	granted, problem := a.Grant(sc)
	return Info{
		Name: sc.Name, Members: orEmpty(sc.Members), Profiles: orEmpty(sc.Profiles), Own: sc.Own != nil,
		Users: orEmpty(sc.Users), OAuthOnly: sc.OAuthOnly,
		Created: sc.Created, LastUsed: sc.LastUsed, Granted: granted, Problem: problem,
	}
}

// Infos gives every scope as the API shows it, sorted by name.
func (a *Authz) Infos() []Info {
	all := a.All()
	out := make([]Info, 0, len(all))
	for _, sc := range all {
		out = append(out, a.Info(sc))
	}
	return out
}

// All gives every scope, sorted by name.
func (a *Authz) All() []Scope { return a.book.all() }

// Get gives one scope.
func (a *Authz) Get(name string) (Scope, error) { return a.book.get(name) }

// Flush writes the last use of the keys, when one changed.
func (a *Authz) Flush(ctx context.Context) error { return a.book.flush(ctx) }

// Held gives the scopes that hold each project of a host.
func (a *Authz) Held(host string) map[string][]string {
	held := map[string][]string{}
	for _, sc := range a.book.all() {
		for _, m := range sc.Members {
			if m.Host == host {
				held[m.Project] = append(held[m.Project], sc.Name)
			}
		}
	}
	return held
}

// stamp is the time of a change, to the second.
func (a *Authz) stamp() time.Time { return a.cfg.Now().UTC().Truncate(time.Second) }

// Create checks a new scope and stores it with a new key. It gives the key, which the hub does not keep.
func (a *Authz) Create(ctx context.Context, name string, members []Member, profiles []string) (string, error) {
	if !names.Valid(name) {
		return "", ErrName
	}
	members, profiles, err := a.validate(members, profiles)
	if err != nil {
		return "", err
	}
	return a.add(ctx, &Scope{Name: name, Members: members, Profiles: profiles})
}

// CreateOwn makes the scope of a new project. The hub may not have read a new project of a peer yet, so it does
// not check the member: the peer just made it, and a scope with one project and no profile keeps the rule.
func (a *Authz) CreateOwn(ctx context.Context, name string, m Member) (string, error) {
	if !names.Valid(name) {
		return "", ErrName
	}
	return a.add(ctx, &Scope{Name: name, Members: []Member{m}, Own: &m})
}

// add stores a new scope with a new key, and gives the key.
func (a *Authz) add(ctx context.Context, sc *Scope) (string, error) {
	key, hash, err := newKey()
	if err != nil {
		return "", err
	}
	sc.Hash, sc.Created, sc.Added = hash, a.stamp(), map[string]time.Time{}
	for _, m := range sc.Members {
		sc.Added[m.String()] = sc.Created
	}
	return key, a.book.change(ctx, func(scopes map[string]*Scope) error {
		if _, ok := scopes[sc.Name]; ok {
			return ErrExists
		}
		scopes[sc.Name] = sc
		return nil
	})
}

// Edit is a change of a scope. A nil field does not change.
type Edit struct {
	Members   *[]Member
	Profiles  *[]string
	Users     *[]string
	OAuthOnly *bool
}

// Update changes a scope. It gives the scope as it checked it, or none when the check failed.
func (a *Authz) Update(ctx context.Context, name string, e Edit) (Scope, error) {
	old, err := a.book.get(name)
	if err != nil {
		return Scope{}, err
	}
	next := *old.clone()
	if e.Members != nil {
		next.Members = *e.Members
	}
	if e.Profiles != nil {
		next.Profiles = *e.Profiles
	}
	if e.Users != nil {
		next.Users = *e.Users
	}
	if e.OAuthOnly != nil {
		next.OAuthOnly = *e.OAuthOnly
	}
	if next.Members, next.Profiles, err = a.validate(next.Members, next.Profiles); err != nil {
		return Scope{}, err
	}
	if next.Users, err = validUsers(next.Users); err != nil {
		return Scope{}, err
	}
	if next.OAuthOnly && len(next.Users) == 0 {
		return Scope{}, invalidUsers("a scope that refuses its key needs at least one user")
	}
	return next, a.book.change(ctx, func(scopes map[string]*Scope) error {
		sc := scopes[name]
		if sc == nil {
			return ErrNoScope
		}
		for _, m := range next.Members {
			if !slices.Contains(sc.Members, m) {
				if sc.Added == nil {
					sc.Added = map[string]time.Time{}
				}
				sc.Added[m.String()] = a.stamp()
			}
		}
		sc.Members, sc.Profiles, sc.Users, sc.OAuthOnly = next.Members, next.Profiles, next.Users, next.OAuthOnly
		return nil
	})
}

// Rotate gives a scope a new key. The old key stops at once.
func (a *Authz) Rotate(ctx context.Context, name string) (string, error) {
	key, hash, err := newKey()
	if err != nil {
		return "", err
	}
	return key, a.book.change(ctx, func(scopes map[string]*Scope) error {
		sc := scopes[name]
		if sc == nil {
			return ErrNoScope
		}
		sc.Hash, sc.Created, sc.LastUsed = hash, a.stamp(), time.Time{}
		return nil
	})
}

// Remove deletes a scope and its key.
func (a *Authz) Remove(ctx context.Context, name string) error {
	return a.book.change(ctx, func(scopes map[string]*Scope) error {
		if scopes[name] == nil {
			return ErrNoScope
		}
		delete(scopes, name)
		return nil
	})
}

// DropProject takes a removed project out of each scope. A scope made for it that holds nothing else goes too. It
// takes out only a member added before since, so that a read of a peer that started before a new project does not
// remove it. It gives the names of the scopes that changed and of those that went, sorted.
func (a *Authz) DropProject(ctx context.Context, m Member, since time.Time) (changed, removed []string, err error) {
	err = a.book.change(ctx, func(scopes map[string]*Scope) error {
		for name, sc := range scopes {
			if !slices.Contains(sc.Members, m) || sc.Added[m.String()].After(since) {
				continue
			}
			sc.Members = slices.DeleteFunc(sc.Members, func(x Member) bool { return x == m })
			delete(sc.Added, m.String())
			if sc.Own != nil && *sc.Own == m && len(sc.Members) == 0 {
				delete(scopes, name)
				removed = append(removed, name)
				continue
			}
			changed = append(changed, name)
		}
		return nil
	})
	slices.Sort(changed)
	slices.Sort(removed)
	return changed, removed, err
}

// orEmpty gives an empty slice for nil, so that JSON shows [] and not null.
func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
