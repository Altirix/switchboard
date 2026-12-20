package authz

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

// This file keeps the scopes in the store. A scope holds projects, maybe of several hosts, and profiles. It has one
// key, and the users that may use it with a sign-in of the edge. The hub keeps only the key's hash.

// KeyPrefix starts each scope key, so that a person or a secret scanner can see what it is.
const KeyPrefix = "sbk_"

// keyBytes is the random part of a key. A key has 256 random bits, so one round of SHA-256 is a safe hash.
const keyBytes = 32

// Member is a project of a scope: its host and its name.
type Member struct {
	Host    string `json:"host"`
	Project string `json:"project"`
}

func (m Member) String() string { return m.Host + "/" + m.Project }

// Scope is a scope as the store keeps it.
type Scope struct {
	Name     string   `json:"name"`
	Members  []Member `json:"members"`
	Profiles []string `json:"profiles,omitempty"`
	// Own is the project that the scope was made for, with the project. The scope goes when that project goes and
	// the scope holds nothing else.
	Own *Member `json:"own,omitempty"`
	// Added is when each member was added, by Member.String. A read of a peer that started before then does not
	// remove the member.
	Added map[string]time.Time `json:"added,omitempty"`
	// Hash is the hex SHA-256 of the whole key, the prefix too.
	// Users may use the scope with a sign-in that the edge verified, by the subject of their token.
	Users []string `json:"users,omitempty"`
	// OAuthOnly refuses the key: only Users open the scope.
	OAuthOnly bool      `json:"oauthOnly,omitempty"`
	Hash      string    `json:"hash"`
	Created   time.Time `json:"created"`
	LastUsed  time.Time `json:"lastUsed,omitzero"`
	sum       [sha256.Size]byte
}

// clone gives a copy of sc that shares no slice or map with it.
func (sc *Scope) clone() *Scope {
	c := *sc
	c.Members, c.Profiles, c.Added = slices.Clone(sc.Members), slices.Clone(sc.Profiles), maps.Clone(sc.Added)
	c.Users = slices.Clone(sc.Users)
	return &c
}

// The errors of the scopes.
var (
	ErrNoScope = errors.New("no such scope")
	ErrExists  = errors.New("a scope with this name exists")
	ErrName    = errors.New("a scope name is 1 to 63 of a-z, 0-9 and -")
)

// docs is the collection of the scopes, by name.
const docs state.Coll[Scope] = "scopes"

// oldFile is the scopes.json of the versions before the store.
type oldFile struct {
	Version int      `json:"version"`
	Scopes  []*Scope `json:"scopes"`
}

// book is the scopes in the store, with an index in memory by key hash for the edge's check.
type book struct {
	st     *state.Store
	mu     sync.Mutex
	scopes map[string]*Scope
	byHash map[[sha256.Size]byte]*Scope
	// dirty is true when a LastUsed changed since the last write.
	dirty bool
}

// load reads the scopes from the store. The first start of this version moves scopes.json in.
func load(ctx context.Context, st *state.Store, stateDir string) (*book, error) {
	err := st.Import(ctx, stateDir, "scopes.json", func(tx *state.Tx, raw []byte) error {
		var f oldFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return err
		}
		if f.Version != 1 {
			return fmt.Errorf("version %d is not known", f.Version)
		}
		for _, sc := range f.Scopes {
			if err := docs.Put(tx, sc.Name, *sc); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	all, err := docs.ReadAll(ctx, st, "")
	if err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	b := &book{st: st, scopes: make(map[string]*Scope, len(all))}
	for name, sc := range all {
		b.scopes[name] = &sc
	}
	return b, b.index()
}

// index makes byHash. It needs b.mu, or no other user of b.
func (b *book) index() error {
	b.byHash = map[[sha256.Size]byte]*Scope{}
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
func (b *book) save(ctx context.Context) error {
	err := b.st.Update(ctx, func(tx *state.Tx) error {
		if err := docs.DeletePrefix(tx, ""); err != nil {
			return err
		}
		for name, sc := range b.scopes {
			if err := docs.Put(tx, name, *sc); err != nil {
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
func (b *book) change(ctx context.Context, f func(scopes map[string]*Scope) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.scopes
	b.scopes = make(map[string]*Scope, len(old))
	for name, sc := range old {
		b.scopes[name] = sc.clone()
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
func (b *book) all() []Scope {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Scope, 0, len(b.scopes))
	for _, name := range slices.Sorted(maps.Keys(b.scopes)) {
		out = append(out, *b.scopes[name].clone())
	}
	return out
}

// get gives a copy of one scope.
func (b *book) get(name string) (Scope, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	sc, ok := b.scopes[name]
	if !ok {
		return Scope{}, ErrNoScope
	}
	return *sc.clone(), nil
}

// match finds the scope of a key and marks it used, in memory only. A map read by the key's SHA-256 finds it: the
// time does not depend on how much of the key is right.
func (b *book) match(key string, now time.Time) (Scope, bool) {
	if !strings.HasPrefix(key, KeyPrefix) {
		return Scope{}, false
	}
	sum := sha256.Sum256([]byte(key))
	b.mu.Lock()
	defer b.mu.Unlock()
	sc, ok := b.byHash[sum]
	if !ok {
		return Scope{}, false
	}
	b.used(sc, now)
	return *sc.clone(), true
}

// used marks a scope used, in memory only. It needs b.mu.
func (b *book) used(sc *Scope, now time.Time) {
	sc.LastUsed = now.UTC().Truncate(time.Second)
	b.dirty = true
}

// forUser finds the scope of a user that opens a path and marks it used. When name is not "", only that scope can
// match. Of several, the first by name wins, so that each request of a session finds the same scope. It calls opens
// without the lock, as opens asks the hosts.
func (b *book) forUser(user, name string, now time.Time, opens func(Scope) bool) (Scope, bool) {
	for _, sc := range b.all() {
		if (name != "" && sc.Name != name) || !slices.Contains(sc.Users, user) || !opens(sc) {
			continue
		}
		b.mu.Lock()
		if cur := b.scopes[sc.Name]; cur != nil {
			b.used(cur, now)
		}
		b.mu.Unlock()
		return sc, true
	}
	return Scope{}, false
}

// flush writes the LastUsed times when one changed, so that a busy key does not write the store for each check.
func (b *book) flush(ctx context.Context) error {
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
