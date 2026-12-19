package portal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/state"
)

// This file keeps the scopes on the hub (docs/design.md, section 12.3). A scope holds projects, maybe of several
// hosts, and profiles. It has one key. The hub keeps only the key's hash. The edge asks the hub whether a key opens a
// path (scopecheck.go), and each gateway checks again that the scope holds its project.

// KeyPrefix starts each scope key, so that a person or a secret scanner can see what it is.
const KeyPrefix = "sbk_"

// keyBytes is the random part of a key. A key has 256 random bits, so one round of SHA-256 is a safe hash.
const keyBytes = 32

// ScopeMember is a project of a scope: its host and its name.
type ScopeMember struct {
	Host    string `json:"host"`
	Project string `json:"project"`
}

func (m ScopeMember) String() string { return m.Host + "/" + m.Project }

// storedScope is a scope in the store.
type storedScope struct {
	Name     string        `json:"name"`
	Members  []ScopeMember `json:"members"`
	Profiles []string      `json:"profiles,omitempty"`
	// Own is the project that the scope was made for, with the project. The scope goes when that project goes and
	// the scope holds nothing else.
	Own *ScopeMember `json:"own,omitempty"`
	// Added is when each member was added, by ScopeMember.String. A read of a peer that started before then does not
	// remove the member.
	Added map[string]time.Time `json:"added,omitempty"`
	// Hash is the hex SHA-256 of the whole key, the prefix too.
	Hash     string    `json:"hash"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"lastUsed,omitzero"`
	sum      [sha256.Size]byte
}

type scopesFile struct {
	Version int            `json:"version"`
	Scopes  []*storedScope `json:"scopes"`
}

// ScopeInfo is a scope as the API and the pages show it. It never holds the key or its hash.
type ScopeInfo struct {
	Name     string        `json:"name"`
	Members  []ScopeMember `json:"members"`
	Profiles []string      `json:"profiles"`
	Own      bool          `json:"own"`
	Created  time.Time     `json:"created"`
	LastUsed time.Time     `json:"lastUsed,omitzero"`
	// Granted are the profiles that the edge's check opens now. Problem says why it opens fewer than Profiles.
	Granted []string `json:"granted"`
	Problem string   `json:"problem,omitempty"`
}

// NewScope is a scope with its new key. The hub gives the key once and does not keep it.
type NewScope struct {
	Scope ScopeInfo `json:"scope"`
	Key   string    `json:"key"`
}

// scopeEdit is the body of POST and PATCH /api/v1/scopes. PATCH changes only the fields that it names.
type scopeEdit struct {
	Name     string         `json:"name,omitempty"`
	Members  *[]ScopeMember `json:"members,omitempty"`
	Profiles *[]string      `json:"profiles,omitempty"`
}

// The errors of the scopes.
var (
	errNoScope     = errors.New("no such scope")
	errScopeExists = errors.New("a scope with this name exists")
	errScopeName   = errors.New("a scope name is 1 to 63 of a-z, 0-9 and -")
)

// scopeDocs is the collection of the hub's scopes, by name.
const scopeDocs state.Coll[storedScope] = "scopes"

// scopeBook is the scopes of the hub, kept in the store, with an index in memory by key hash for the edge's check.
type scopeBook struct {
	st     *state.Store
	mu     sync.Mutex
	scopes map[string]*storedScope
	byHash map[[sha256.Size]byte]*storedScope
	// dirty is true when a LastUsed changed since the last write.
	dirty bool
}

// loadScopes reads the scopes from the store. The first start of this version moves scopes.json in.
func loadScopes(ctx context.Context, st *state.Store, stateDir string) (*scopeBook, error) {
	err := st.Import(ctx, stateDir, "scopes.json", func(tx *state.Tx, raw []byte) error {
		var f scopesFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return err
		}
		if f.Version != 1 {
			return fmt.Errorf("version %d is not known", f.Version)
		}
		for _, sc := range f.Scopes {
			if err := scopeDocs.Put(tx, sc.Name, *sc); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	all, err := scopeDocs.ReadAll(ctx, st, "")
	if err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	b := &scopeBook{st: st, scopes: make(map[string]*storedScope, len(all))}
	for name, sc := range all {
		b.scopes[name] = &sc
	}
	return b, b.index()
}

// index makes byHash. It needs b.mu, or no other user of b.
func (b *scopeBook) index() error {
	b.byHash = map[[sha256.Size]byte]*storedScope{}
	for _, sc := range b.scopes {
		sum, err := hex.DecodeString(sc.Hash)
		if err != nil || len(sum) != sha256.Size {
			return fmt.Errorf("scopes: scope %s has a bad hash", sc.Name)
		}
		sc.sum = [sha256.Size]byte(sum)
		b.byHash[sc.sum] = sc
	}
	return nil
}

// save writes every scope to the store in one transaction. It needs b.mu.
func (b *scopeBook) save(ctx context.Context) error {
	err := b.st.Update(ctx, func(tx *state.Tx) error {
		if err := scopeDocs.DeletePrefix(tx, ""); err != nil {
			return err
		}
		for name, sc := range b.scopes {
			if err := scopeDocs.Put(tx, name, *sc); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		b.dirty = false
	}
	return err
}

// change runs f on a copy of the scopes under the lock, then writes them. When f or the write fails, nothing
// changes.
func (b *scopeBook) change(ctx context.Context, f func(scopes map[string]*storedScope) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.scopes
	b.scopes = make(map[string]*storedScope, len(old))
	for name, sc := range old {
		c := *sc
		c.Members, c.Profiles, c.Added = slices.Clone(sc.Members), slices.Clone(sc.Profiles), maps.Clone(sc.Added)
		b.scopes[name] = &c
	}
	err := f(b.scopes)
	if err == nil {
		err = b.save(ctx)
	}
	if err != nil {
		b.scopes = old
	}
	return errors.Join(err, b.index())
}

// all gives a copy of every scope, sorted by name.
func (b *scopeBook) all() []storedScope {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]storedScope, 0, len(b.scopes))
	for _, name := range slices.Sorted(maps.Keys(b.scopes)) {
		sc := *b.scopes[name]
		sc.Members, sc.Profiles = slices.Clone(sc.Members), slices.Clone(sc.Profiles)
		out = append(out, sc)
	}
	return out
}

// get gives a copy of one scope.
func (b *scopeBook) get(name string) (storedScope, error) {
	for _, sc := range b.all() {
		if sc.Name == name {
			return sc, nil
		}
	}
	return storedScope{}, errNoScope
}

// match finds the scope of a key and marks it used, in memory only. A map read by the key's SHA-256 finds it: the
// time does not depend on how much of the key is right.
func (b *scopeBook) match(key string, now time.Time) (storedScope, bool) {
	if !strings.HasPrefix(key, KeyPrefix) {
		return storedScope{}, false
	}
	sum := sha256.Sum256([]byte(key))
	b.mu.Lock()
	defer b.mu.Unlock()
	sc, ok := b.byHash[sum]
	if !ok {
		return storedScope{}, false
	}
	sc.LastUsed = now.UTC().Truncate(time.Second)
	b.dirty = true
	c := *sc
	c.Members, c.Profiles = slices.Clone(sc.Members), slices.Clone(sc.Profiles)
	return c, true
}

// flush writes the LastUsed times when one changed, so that a busy key does not write the file for each check.
func (b *scopeBook) flush(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.dirty {
		return nil
	}
	return b.save(ctx)
}

// newKey makes a key, and its hash in hex.
func newKey() (key, hash string, err error) {
	raw := make([]byte, keyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	key = KeyPrefix + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(sum[:]), nil
}

// presentedKey gives the key of a header value. A "Bearer " in front is taken away.
func presentedKey(v string) string {
	v = strings.TrimSpace(v)
	if scheme, rest, ok := strings.Cut(v, " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(rest)
	}
	return v
}
