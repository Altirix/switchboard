package portal

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is the hosts that the owner adds in the portal (docs/design.md, section 12.7). They are user data, as
// projects are, kept in the state store. The store names each host's token file, but never holds a token: the token
// files are in portal.hostTokenDir. The peers of the Nix config stay read-only.

// hostBook holds the hub's peers. Readers take the map without a lock. A change makes a new map, saves it and then
// swaps the map, so a reader sees all of a change or none of it.
type hostBook struct {
	// open is true when the owner may add hosts: the portal is not a peer, or Nix gives it peers too.
	open bool
	// tokens is the folder of the token files.
	tokens tokenFolder
	peers  atomic.Pointer[map[string]*peer]
	// mu keeps one change at a time, from the read of the map to its swap.
	mu sync.Mutex
	// wake tells RunPeers to read the peers now, after a change.
	wake chan struct{}
}

// maxToken limits a token, which the hub sends in a header.
const maxToken = 4096

var (
	errNoHost     = errors.New("no such host")
	errHostExists = errors.New("a host with this name exists")
	errHostNix    = errors.New("the host is managed by Nix: change it in portal.peers")
)

// HostEntry is a host as the hosts API gives it. It never holds the token.
type HostEntry struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	// Managed is "nix" for a peer of the Nix config, and "portal" for a host added in the portal.
	Managed string `json:"managed"`
	// TokenFile is the name of the token file of a host added in the portal.
	TokenFile string `json:"tokenFile,omitempty"`
}

// HostChange is the body of an add or a replace. On a replace, an empty URL keeps the old one, and an empty token
// file keeps the old one when the URL does not change.
type HostChange struct {
	Name string `json:"name,omitempty"`
	URL  string `json:"url,omitempty"`
	// TokenFile is the name of the host's token file in portal.hostTokenDir.
	TokenFile string `json:"tokenFile,omitempty"`
}

// hostsFile is hosts.json of an older version. Version 1 held each token. Version 2 names a token file instead.
type hostsFile struct {
	Version int         `json:"version"`
	Hosts   []savedHost `json:"hosts"`
}

type savedHost struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	TokenFile string `json:"tokenFile,omitempty"`
	// Token is the token of version 1. The import moves it to a token file.
	Token string `json:"token,omitempty"`
}

// hostDocs is the collection of the hosts added in the portal, by name.
const hostDocs state.Coll[savedHost] = "hosts"

// loadHosts adds the saved hosts to peers. A saved host that the config now refuses, such as one with the name of a
// Nix peer, is left out with a warning: Nix wins. The next change saves the hosts without it. A token file that is
// missing or bad does not stop the load: the Hosts page shows the problem. The first start of this version moves
// hosts.json into the store, and the token of a host of version 1 to a token file.
func (p *Portal) loadHosts(ctx context.Context, peers map[string]*peer) error {
	if err := p.srv.State().Import(ctx, p.stateDir, "hosts.json", p.importHosts); err != nil {
		return fmt.Errorf("portal hosts: %w", err)
	}
	saved, err := hostDocs.ReadAll(ctx, p.srv.State(), "")
	if err != nil {
		return fmt.Errorf("portal hosts: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(saved)) {
		h := saved[name]
		if err := p.checkHost(h.Name, h.URL, h.TokenFile, peers); err != nil {
			p.opt.Log.Warn("portal host left out", "host", h.Name, "error", err.Error())
			continue
		}
		peers[h.Name] = p.newPeer(h.Name, h.URL, h.TokenFile, nil)
	}
	return nil
}

// importHosts moves hosts.json into the store.
func (p *Portal) importHosts(tx *state.Tx, b []byte) error {
	var f hostsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if f.Version > 2 {
		return fmt.Errorf("version %d is not known", f.Version)
	}
	for _, h := range f.Hosts {
		// A host of version 1 gets a token file of its own name.
		h.TokenFile = cmp.Or(h.TokenFile, h.Name)
		if h.Token != "" {
			if err := p.moveToken(h.Name, h.TokenFile, h.Token); err != nil {
				return err
			}
		}
		h.Token = ""
		if err := hostDocs.Put(tx, h.Name, h); err != nil {
			return err
		}
	}
	return nil
}

// moveToken writes the token of a host of version 1 to its token file, with mode 0600. A file that is there
// already must hold the same token, as after a load that stopped part way.
func (p *Portal) moveToken(host, name, token string) error {
	b, err := checkToken([]byte(token))
	if err == nil {
		err = p.hosts.tokens.write(name, b)
	}
	if err != nil {
		return fmt.Errorf("move the token of host %s to a file: %s", host, problemText(err))
	}
	p.opt.Log.Info("portal host token moved to a file", "host", host, "file", filepath.Join(p.hosts.tokens.dir, name))
	return nil
}

// saveHosts saves the hosts added in the portal, in one transaction.
func (p *Portal) saveHosts(ctx context.Context, peers map[string]*peer) error {
	return p.srv.State().Update(ctx, func(tx *state.Tx) error {
		if err := hostDocs.DeletePrefix(tx, ""); err != nil {
			return err
		}
		for name, pe := range peers {
			if pe.nix {
				continue
			}
			if err := hostDocs.Put(tx, name, savedHost{Name: name, URL: pe.base.String(), TokenFile: pe.tokenFile}); err != nil {
				return err
			}
		}
		return nil
	})
}

// checkHost checks a host that the owner adds: its name against the hub's and the Nix peers', its address, and the
// name of its token file. It does not read the token file.
func (p *Portal) checkHost(name, rawURL, tokenFile string, peers map[string]*peer) error {
	if err := gateway.CheckPeerName(name, p.cfg.Host); err != nil {
		return badRequest("host %q: %s", name, err.Error())
	}
	if pe, ok := peers[name]; ok {
		if pe.nix {
			return errHostNix
		}
		return errHostExists
	}
	if err := gateway.CheckPeerURL(rawURL); err != nil {
		return badRequest("host %s: %s", name, err.Error())
	}
	return checkTokenName(tokenFile)
}

// changeHosts runs one change of the hosts. change gets a copy of the map to edit. The new map is saved, then made
// live, so a failed write changes nothing.
func (p *Portal) changeHosts(ctx context.Context, change func(map[string]*peer) error) error {
	p.hosts.mu.Lock()
	defer p.hosts.mu.Unlock()
	peers := maps.Clone(p.peers())
	if err := change(peers); err != nil {
		return err
	}
	if err := p.saveHosts(ctx, peers); err != nil {
		return err
	}
	p.hosts.peers.Store(&peers)
	select {
	case p.hosts.wake <- struct{}{}:
	default:
	}
	return nil
}

// dataPeer gives the peer of a host that the owner added, or an error for a Nix peer or no peer.
func dataPeer(peers map[string]*peer, name string) (*peer, error) {
	pe, ok := peers[name]
	switch {
	case !ok:
		return nil, errNoHost
	case pe.nix:
		return nil, errHostNix
	}
	return pe, nil
}

func entryOf(pe *peer) HostEntry {
	e := HostEntry{Name: pe.name, URL: pe.base.String(), Managed: "portal", TokenFile: pe.tokenFile}
	if pe.nix {
		e.Managed = "nix"
	}
	return e
}

func (p *Portal) addHost(r *http.Request, c HostChange) (HostEntry, error) {
	var added *peer
	err := p.changeHosts(r.Context(), func(peers map[string]*peer) error {
		err := p.checkHost(c.Name, c.URL, c.TokenFile, peers)
		if err == nil {
			_, err = p.hosts.tokens.read(c.TokenFile)
		}
		if err == nil {
			added = p.newPeer(c.Name, c.URL, c.TokenFile, nil)
			peers[c.Name] = added
		}
		return err
	})
	err = p.record(r, gateway.AuditEntry{Action: "host.create", Target: c.Name}, "refused", err)
	if err != nil {
		return HostEntry{}, err
	}
	return entryOf(added), nil
}

// replaceHost changes the address or the token file of a host that the owner added. An empty field keeps the old
// value, but a new address needs the token file named again: the hub sends the token there. The token file must be
// good, also when it is the old one.
func (p *Portal) replaceHost(r *http.Request, name string, c HostChange) (HostEntry, error) {
	var changed *peer
	var what []string
	err := p.changeHosts(r.Context(), func(peers map[string]*peer) error {
		old, err := dataPeer(peers, name)
		if err != nil {
			return err
		}
		if c.URL == "" && c.TokenFile == "" {
			return badRequest("give a new url, a new token file, or both")
		}
		rawURL, tokenFile := cmp.Or(c.URL, old.base.String()), cmp.Or(c.TokenFile, old.tokenFile)
		if err := gateway.CheckPeerURL(rawURL); err != nil {
			return badRequest("host %s: %s", name, err.Error())
		}
		if rawURL != old.base.String() && c.TokenFile == "" {
			return badRequest("a new address needs the token file too: the hub sends its token there. The file now is %s", old.tokenFile)
		}
		if _, err := p.hosts.tokens.read(tokenFile); err != nil {
			return err
		}
		if rawURL != old.base.String() {
			what = append(what, "new url")
		}
		if tokenFile != old.tokenFile {
			what = append(what, "new token file")
		}
		changed = p.newPeer(name, rawURL, tokenFile, nil)
		peers[name] = changed
		return nil
	})
	err = p.record(r, gateway.AuditEntry{Action: "host.replace", Target: name, Detail: strings.Join(what, ", ")}, "refused", err)
	if err != nil {
		return HostEntry{}, err
	}
	return entryOf(changed), nil
}

func (p *Portal) removeHost(r *http.Request, name string) error {
	err := p.changeHosts(r.Context(), func(peers map[string]*peer) error {
		if _, err := dataPeer(peers, name); err != nil {
			return err
		}
		delete(peers, name)
		return nil
	})
	return p.record(r, gateway.AuditEntry{Action: "host.remove", Target: name}, "refused", err)
}

func (p *Portal) apiHosts(w http.ResponseWriter, _ *http.Request) {
	peers := p.peers()
	out := make([]HostEntry, 0, len(peers))
	for _, name := range slices.Sorted(maps.Keys(peers)) {
		out = append(out, entryOf(peers[name]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Portal) apiAddHost(r *http.Request, c HostChange) (any, error) { return p.addHost(r, c) }

func (p *Portal) apiReplaceHost(r *http.Request, c HostChange) (any, error) {
	return p.replaceHost(r, r.PathValue("host"), c)
}

func (p *Portal) apiRemoveHost(w http.ResponseWriter, r *http.Request) {
	answer(w, http.StatusNoContent, nil, p.removeHost(r, r.PathValue("host")))
}

// hostForm is what the Hosts page's forms show again after a problem. It names the token file, never a token.
type hostForm struct {
	// Host is the host of a replace, or empty for an add.
	Host, Name, URL, TokenFile, Problem string
}

func (p *Portal) hostsPage(w http.ResponseWriter, r *http.Request) {
	p.renderHosts(w, r, http.StatusOK, hostForm{})
}

func (p *Portal) renderHosts(w http.ResponseWriter, r *http.Request, status int, form hostForm) {
	p.render(w, r, status, "hosts", "Hosts", "hosts", map[string]any{
		"Rows": p.hostRows(r.Context()), "Every": peerEvery, "Version": cmp.Or(p.opt.Version, "dev"), "Form": form,
		"TokenDir": p.hosts.tokens.dir,
	})
}

func (p *Portal) createHost(w http.ResponseWriter, r *http.Request) {
	c := HostChange{
		Name: strings.TrimSpace(r.PostFormValue("name")), URL: strings.TrimSpace(r.PostFormValue("url")),
		TokenFile: strings.TrimSpace(r.PostFormValue("tokenFile")),
	}
	if _, err := p.addHost(r, c); err != nil {
		p.renderHosts(w, r, statusOf(err), hostForm{Name: c.Name, URL: c.URL, TokenFile: c.TokenFile, Problem: problemText(err)})
		return
	}
	p.redirect(w, r, "/hosts", "host-added")
}

func (p *Portal) changeHost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("host")
	c := HostChange{URL: strings.TrimSpace(r.PostFormValue("url")), TokenFile: strings.TrimSpace(r.PostFormValue("tokenFile"))}
	_, err := p.replaceHost(r, name, c)
	switch {
	case errors.Is(err, errNoHost):
		p.redirect(w, r, "/hosts", "not-found")
	case err != nil:
		p.renderHosts(w, r, statusOf(err), hostForm{Host: name, URL: c.URL, TokenFile: c.TokenFile, Problem: problemText(err)})
	default:
		p.redirect(w, r, "/hosts", "host-replaced")
	}
}

func (p *Portal) dropHost(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("host")
	if r.PostFormValue("confirm") != name {
		p.redirect(w, r, "/hosts", "name-mismatch")
		return
	}
	err := p.removeHost(r, name)
	switch {
	case errors.Is(err, errNoHost):
		p.redirect(w, r, "/hosts", "not-found")
	case err != nil:
		p.redirect(w, r, "/hosts", "refused")
	default:
		p.redirect(w, r, "/hosts", "host-removed")
	}
}

func (p *Portal) hostRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /hosts", p.hostsPage)
	m.HandleFunc("POST /hosts", p.createHost)
	m.HandleFunc("POST /hosts/{host}", p.changeHost)
	m.HandleFunc("POST /hosts/{host}/remove", p.dropHost)
	m.HandleFunc("GET /api/v1/hosts", p.apiHosts)
	m.HandleFunc("POST /api/v1/hosts", jsonAPI("host", http.StatusCreated, p.apiAddHost))
	m.HandleFunc("PUT /api/v1/hosts/{host}", jsonAPI("host", http.StatusOK, p.apiReplaceHost))
	m.HandleFunc("DELETE /api/v1/hosts/{host}", p.apiRemoveHost)
}
