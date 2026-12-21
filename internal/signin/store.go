package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Altirix/switchboard/internal/guard"
	"github.com/Altirix/switchboard/internal/names"
)

// This file keeps a sign-in in a file of the user's own: the provider, the client and the tokens. The folder has
// mode 0700 and each file 0600, as the tokens open the user's scopes.

// Profile is one sign-in, by a name of the user's choice.
type Profile struct {
	Issuer   string   `json:"issuer"`
	Provider Provider `json:"provider"`
	ClientID string   `json:"clientId"`
	Scope    string   `json:"scope"`
	Token    Token    `json:"token"`
	// ProxySecret is the first part of each path that the local proxy takes for this profile (Proxy). A new
	// sign-in keeps it, so that a client's proxy address stays the same.
	ProxySecret string `json:"proxySecret,omitempty"`
}

// Store is the folder of the profiles.
type Store struct {
	Dir string
}

// ErrNoProfile is the error of a profile that has no file: the user has not signed in.
var ErrNoProfile = errors.New("not signed in")

// maxProfile bounds a profile file.
const maxProfile = 256 << 10

// file gives the file name of a profile. A name is 1 to 63 of a-z, 0-9 and -.
func file(name string) (string, error) {
	if !names.Valid(name) {
		return "", fmt.Errorf("profile %q: use 1 to 63 of a-z, 0-9 and -", name)
	}
	return name + ".json", nil
}

// Load reads a profile.
func (s Store) Load(name string) (Profile, error) {
	base, err := file(name)
	if err != nil {
		return Profile{}, err
	}
	f, err := openIn(s.Dir, base)
	if errors.Is(err, fs.ErrNotExist) {
		return Profile{}, fmt.Errorf("profile %s: %w: run switchboard auth login", name, ErrNoProfile)
	}
	if err != nil {
		return Profile{}, err
	}
	defer func() { _ = f.Close() }()
	b, err := guard.ReadAll(f, maxProfile)
	if err != nil {
		return Profile{}, err
	}
	var p Profile
	if err := json.Unmarshal(b, &p); err != nil {
		return Profile{}, fmt.Errorf("profile %s: %w", name, err)
	}
	return p, nil
}

// Save writes a profile, after a refresh that runs. So the refresh of an old sign-in cannot replace a new one.
func (s Store) Save(name string, p Profile) error {
	if _, err := file(name); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	// The folder holds tokens: refuse one that others can read, rather than change a folder of the user's.
	if info, err := os.Stat(s.Dir); err != nil {
		return err
	} else if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("the folder %s has mode %o: run chmod 700 on it", s.Dir, info.Mode().Perm())
	}
	unlock, err := s.lock(name)
	if err != nil {
		return err
	}
	defer unlock()
	return s.write(name, p)
}

// write writes a profile, at once and whole. The caller holds its lock.
func (s Store) write(name string, p Profile) error {
	base, err := file(name)
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return guard.WriteFile(filepath.Join(s.Dir, base), b)
}

// openIn opens a file of a folder through os.Root, so that a link cannot lead out of the folder.
func openIn(dir, name string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.Open(name)
}

// early is how long before its end an access token counts as ended, so that a request does not reach the edge
// with a token that ends on the way.
const early = time.Minute

// Fresh gives an access token of a profile that lasts at least a minute more. It refreshes the token when not, and
// saves the new one.
//
// One caller refreshes at a time, in this process or another: a provider may take a refresh token only once, and may
// end the whole sign-in when it sees the token again. The others then find the new token in the file. For the same
// reason, a refresh goes on when ctx ends, such as when the proxy's client leaves: else the new token would be lost.
// The timeout of c.HTTP bounds it.
func (s Store) Fresh(ctx context.Context, c *Client, name string) (string, error) {
	p, err := s.Load(name)
	if err != nil || p.Token.lasts(c.Now()) {
		return p.Token.AccessToken, err
	}
	unlock, err := s.lock(name)
	if err != nil {
		return "", fmt.Errorf("profile %s: %w", name, err)
	}
	defer unlock()
	if p, err = s.Load(name); err != nil || p.Token.lasts(c.Now()) {
		return p.Token.AccessToken, err
	}
	c.Provider, c.ID, c.Scope = p.Provider, p.ClientID, p.Scope
	if p.Token, err = c.Refresh(context.WithoutCancel(ctx), p.Token.RefreshToken); err != nil {
		return "", fmt.Errorf("profile %s: %w", name, err)
	}
	return p.Token.AccessToken, s.write(name, p)
}

// lasts reports whether the access token can serve a request that starts now.
func (t Token) lasts(now time.Time) bool {
	return t.AccessToken != "" && (t.Expiry.IsZero() || now.Add(early).Before(t.Expiry))
}

// lock waits for the lock of a profile, by its valid name, and holds it until unlock. The kernel frees the lock of a process
// that ends.
func (s Store) lock(name string) (unlock func(), err error) {
	root, err := os.OpenRoot(s.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return func() { _ = f.Close() }, nil
}

// ProxySecret gives the proxy secret of a profile. It makes one, and saves it, when the profile has none.
func (s Store) ProxySecret(name string) (string, error) {
	if _, err := s.Load(name); err != nil {
		return "", err
	}
	unlock, err := s.lock(name)
	if err != nil {
		return "", err
	}
	defer unlock()
	p, err := s.Load(name)
	if err != nil || p.ProxySecret != "" {
		return p.ProxySecret, err
	}
	p.ProxySecret = random()
	return p.ProxySecret, s.write(name, p)
}
